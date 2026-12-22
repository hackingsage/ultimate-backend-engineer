"""Settings, from environment variables. Each command checks the ones it needs."""

import os
from dataclasses import dataclass, fields


@dataclass(frozen=True)
class Config:
    database_url: str = ""
    broker_url: str = "http://127.0.0.1:9001"
    broker_password: str = ""  # the broker's read password
    ledger_url: str = "http://127.0.0.1:8081"
    secret_key: str = ""  # every endpoint's secret is computed from it. At least 32 characters; changing it changes all secrets
    addr: str = "127.0.0.1:8095"
    allow_networks: str = ""  # for development only: networks that may be called although they aren't public, like 127.0.0.1/32,::1/128

    @classmethod
    def from_env(cls, env: dict[str, str] | None = None) -> "Config":
        env = os.environ if env is None else env
        return cls(**{f.name: env[f.name.upper()] for f in fields(cls) if env.get(f.name.upper())})

    def require(self, *names: str) -> None:
        """Raises SystemExit naming every setting that is missing, so a command stops before it starts."""
        missing = [n.upper() for n in names if not getattr(self, n)]
        if missing:
            raise SystemExit("set " + ", ".join(missing))
        if "secret_key" in names and len(self.secret_key) < 32:
            raise SystemExit("SECRET_KEY must have at least 32 characters")
