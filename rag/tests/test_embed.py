import functools
import hashlib
import http.server
import tempfile
import threading
import unittest
from pathlib import Path

import numpy as np

from rag import embed

MODEL_DIR = Path(__file__).resolve().parents[1] / "models"


class TestFakeEmbedder(unittest.TestCase):
    def test_unit_rows(self):
        vectors = embed.FakeEmbedder().embed(["one two three", "Four, five! four", "x"])
        self.assertEqual(vectors.shape, (3, embed.FakeEmbedder.dims))
        np.testing.assert_allclose(np.linalg.norm(vectors, axis=1), 1.0, rtol=1e-6)

    def test_same_text_same_vector(self):
        a = embed.FakeEmbedder().embed(["locks both accounts"])
        b = embed.FakeEmbedder().embed(["locks both accounts"])
        np.testing.assert_array_equal(a, b)

    def test_shared_words_are_closer(self):
        q, near, far = embed.FakeEmbedder().embed(["how are passwords stored", "passwords are stored hashed", "load balancing"])
        self.assertGreater(q @ near, q @ far)

    def test_nothing_in_nothing_out(self):
        self.assertEqual(embed.FakeEmbedder().embed([]).shape, (0, embed.FakeEmbedder.dims))


class TestOnnxEmbedder(unittest.TestCase):
    """The one test that needs the real model. It skips, and says so, when the model hasn't been downloaded."""

    def setUp(self):
        if not all((MODEL_DIR / name).exists() for name, _ in embed.FILES.values()):
            self.skipTest(f"the embedding model isn't in {MODEL_DIR}; run: python -m rag model download")

    def test_the_real_model(self):
        model = embed.OnnxEmbedder(MODEL_DIR)
        question, argon, balance = model.embed([
            "How are passwords stored?",
            "We never keep a password itself. We keep its hash, made with Argon2id and a random salt, so that a stolen table "
            "doesn't give the passwords away.",
            "The load balancer spreads requests over the servers in turn, and takes a server out when its health check fails.",
        ])
        self.assertEqual(question.shape, (384,))
        self.assertAlmostEqual(float(np.linalg.norm(question)), 1.0, places=5)
        self.assertGreater(question @ argon, question @ balance)

    def test_a_batch_gives_what_one_at_a_time_gives(self):
        # In a batch, short texts are padded to the longest. The padding must not count in the mean.
        model = embed.OnnxEmbedder(MODEL_DIR)
        texts = ["short", "a much longer text, with many more words in it than the first one has"]
        together = model.embed(texts)
        alone = np.vstack([model.embed([t]) for t in texts])
        np.testing.assert_allclose(together, alone, atol=1e-5)

    # ANCHOR: long_text
    def test_the_end_of_a_long_text_counts(self):
        # The model reads 256 tokens at most. What comes after them must still change the numbers, or a search can never find it.
        model = embed.OnnxEmbedder(MODEL_DIR)
        start = "Balancing load between servers. " * 100
        plain, with_end = model.embed([start, start + "Passwords are hashed with Argon2id. " * 40])
        question = model.embed(["How are passwords hashed?"])[0]
        self.assertGreater(question @ with_end, question @ plain + 0.1)
        # ANCHOR_END: long_text
        long, short = "word " * 2000, "a short one"
        np.testing.assert_allclose(model.embed([long, short]), np.vstack([model.embed([long]), model.embed([short])]), atol=1e-5)


class Quiet(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *args):
        pass


class TestDownload(unittest.TestCase):
    def setUp(self):
        self.served = Path(tempfile.mkdtemp())
        self.target = Path(tempfile.mkdtemp())
        (self.served / "sub").mkdir()
        (self.served / "sub" / "a.bin").write_bytes(b"the model")
        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(Quiet, directory=str(self.served)))
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.base = f"http://127.0.0.1:{self.server.server_port}"

    def files(self, sha: str) -> dict:
        return {"sub/a.bin": ("a.bin", sha)}

    def test_right_checksum(self):
        embed.download(self.target, base_url=self.base, files=self.files(hashlib.sha256(b"the model").hexdigest()))
        self.assertEqual((self.target / "a.bin").read_bytes(), b"the model")
        self.assertEqual(sorted(p.name for p in self.target.iterdir()), ["a.bin"])

    def test_wrong_checksum_is_refused(self):
        with self.assertRaises(ValueError):
            embed.download(self.target, base_url=self.base, files=self.files("0" * 64))
        self.assertEqual(list(self.target.iterdir()), [], "nothing is left behind, not even a part")

    def test_a_good_file_is_not_fetched_again(self):
        files = self.files(hashlib.sha256(b"the model").hexdigest())
        embed.download(self.target, base_url=self.base, files=files)
        (self.served / "sub" / "a.bin").unlink()  # a second fetch would now fail
        embed.download(self.target, base_url=self.base, files=files)

    def test_a_bad_file_is_replaced(self):
        (self.target / "a.bin").write_bytes(b"half a mod")
        embed.download(self.target, base_url=self.base, files=self.files(hashlib.sha256(b"the model").hexdigest()))
        self.assertEqual((self.target / "a.bin").read_bytes(), b"the model")


if __name__ == "__main__":
    unittest.main()
