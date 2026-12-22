"""The embedding model: text to 384 numbers, so that texts that mean the same are close. And a stand-in for tests."""

import hashlib
import os
import re
import urllib.request
from pathlib import Path
from typing import Protocol

import numpy as np
import onnxruntime
from tokenizers import Tokenizer

# ANCHOR: pinned
# The model's repository at one commit, so that a download today and one next year give the same bytes.
BASE_URL = "https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41"
# Where each file is in the repository: its name here, and its SHA-256.
FILES = {
    "onnx/model.onnx": ("model.onnx", "6fd5d72fe4589f189f8ebc006442dbb529bb7ce38f8082112682524616046452"),
    "tokenizer.json": ("tokenizer.json", "be50c3628f2bf5bb5e3a7f17b1f74611b2561a3a27eeab05e5aa30f411572037"),
}
# ANCHOR_END: pinned
MAX_TOKENS = 256  # the most the model reads at once, with the two marks around every text; longer texts are read in pieces


class Embedder(Protocol):
    dims: int

    def embed(self, texts: list[str]) -> np.ndarray:
        """One row per text, each of length 1, so that a dot product is the cosine."""
        ...


# ANCHOR: normalise
def normalise(vectors: np.ndarray) -> np.ndarray:
    # Rows of length 1: then the dot product of two rows is their cosine, and a long text doesn't outweigh a short one.
    lengths = np.linalg.norm(vectors, axis=1, keepdims=True)
    return (vectors / np.maximum(lengths, 1e-12)).astype(np.float32)
# ANCHOR_END: normalise


class OnnxEmbedder:
    """all-MiniLM-L6-v2: the mean of its numbers for each token, then made length 1, as sentence-transformers does."""

    dims = 384

    def __init__(self, model_dir: Path):
        tokenizer = Tokenizer.from_file(str(model_dir / "tokenizer.json"))
        tokenizer.truncation = tokenizer.padding = None  # the file cuts and pads at 128 tokens; embed does both itself
        self.tokenizer = tokenizer.compile()
        self.session = onnxruntime.InferenceSession(str(model_dir / "model.onnx"), providers=["CPUExecutionProvider"])

    # ANCHOR: embed
    def embed(self, texts: list[str]) -> np.ndarray:
        if not texts:
            return np.zeros((0, self.dims), np.float32)
        sums, counts = np.zeros((len(texts), self.dims), np.float32), np.zeros((len(texts), 1), np.float32)
        pieces = []  # (row, tokens): a text longer than the model can read becomes several pieces
        for row, e in enumerate(self.tokenizer.encode_batch(texts)):
            start, *body, end = e.ids  # the marks [CLS] and [SEP], which every piece needs
            for i in range(0, max(len(body), 1), MAX_TOKENS - 2):
                pieces.append((row, [start, *body[i : i + MAX_TOKENS - 2], end]))
        for i in range(0, len(pieces), 32):
            part = pieces[i : i + 32]
            # A batch is one matrix: shorter pieces are padded to the longest.
            mask = np.zeros((len(part), max(len(p) for _, p in part)), np.int64)
            ids = np.zeros_like(mask)
            for n, (_, p) in enumerate(part):
                ids[n, : len(p)], mask[n, : len(p)] = p, 1
            (tokens,) = self.session.run(None, {"input_ids": ids, "attention_mask": mask, "token_type_ids": np.zeros_like(ids)})
            # Padding is 0 in the mask, so it adds nothing and isn't counted.
            for n, (row, p) in enumerate(part):
                sums[row] += (tokens[n] * mask[n, :, None]).sum(axis=0)
                counts[row] += len(p)
        return normalise(sums / counts)  # the mean over all of a text's tokens, whichever piece they were in
    # ANCHOR_END: embed


class FakeEmbedder:
    """A stand-in for tests: each word adds 1 to one of 256 numbers. Texts that share words come out close; nothing else does."""

    dims = 256

    def embed(self, texts: list[str]) -> np.ndarray:
        vectors = np.zeros((len(texts), self.dims), np.float32)
        for row, text in enumerate(texts):
            for word in re.findall(r"\w+", text.lower()):
                # sha256, not hash(): Python's hash of a string changes from run to run.
                vectors[row, int.from_bytes(hashlib.sha256(word.encode()).digest()[:4]) % self.dims] += 1
        return normalise(vectors)  # a text without words stays all zeros


def sha256(path: Path) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        while chunk := f.read(1 << 20):
            h.update(chunk)
    return h.hexdigest()


# ANCHOR: download
def download(model_dir: Path, base_url: str = BASE_URL, files: dict[str, tuple[str, str]] = FILES) -> None:
    """Fetches the files that are missing or wrong. A file whose checksum is wrong is refused, and nothing of it is kept."""
    model_dir.mkdir(parents=True, exist_ok=True)
    for remote, (name, expected) in files.items():
        target = model_dir / name
        if target.exists() and sha256(target) == expected:
            continue
        # Into a part file first, renamed only when complete and checked: a crash or a bad download never leaves a broken model.
        part = model_dir / (name + ".part")
        h = hashlib.sha256()
        try:
            with urllib.request.urlopen(f"{base_url}/{remote}", timeout=60) as response, open(part, "wb") as f:
                while chunk := response.read(1 << 20):
                    h.update(chunk)
                    f.write(chunk)
                f.flush()
                os.fsync(f.fileno())
            if h.hexdigest() != expected:
                raise ValueError(f"{remote}: SHA-256 is {h.hexdigest()}, expected {expected}")
            os.replace(part, target)
        finally:
            part.unlink(missing_ok=True)
# ANCHOR_END: download
