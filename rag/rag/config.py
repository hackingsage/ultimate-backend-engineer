"""Settings, from environment variables. Each command checks the ones it needs."""

import os
from dataclasses import dataclass, fields
from pathlib import Path


@dataclass(frozen=True)
class Config:
    database_url: str = ""
    queue_url: str = "http://127.0.0.1:8082"
    queue_producer_token: str = ""  # adds the jobs that read documents in
    queue_worker_token: str = ""  # takes them
    llm_url: str = "http://127.0.0.1:8080"
    api_keys: tuple[str, ...] = ()  # none: the API listens on this machine only
    addr: str = "127.0.0.1:8090"
    model_dir: Path = Path(__file__).resolve().parent.parent / "models"  # rag/models, wherever you start from
    embedder: str = "onnx"  # "fake" gives deterministic numbers without the model, for tests
    first_word: float = 240.0  # seconds until the model's first word. gemma-3-4b took up to 196 on a laptop's processor, 33 with its GPU

    @classmethod
    def from_env(cls, env: dict[str, str] | None = None) -> "Config":
        env = os.environ if env is None else env
        given = {f.name: env[f.name.upper()] for f in fields(cls) if env.get(f.name.upper())}
        if "api_keys" in given:
            given["api_keys"] = tuple(k.strip() for k in given["api_keys"].split(",") if k.strip())
        if "first_word" in given:
            given["first_word"] = float(given["first_word"])
        if "model_dir" in given:
            given["model_dir"] = Path(given["model_dir"])
        return cls(**given)

    def require(self, *names: str) -> None:
        """Raises SystemExit naming every setting that is missing, so a command stops before it starts."""
        missing = [n.upper() for n in names if not getattr(self, n)]
        if missing:
            raise SystemExit("set " + ", ".join(missing))
