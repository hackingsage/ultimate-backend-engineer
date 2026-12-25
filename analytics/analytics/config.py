"""Settings, from environment variables."""

import ipaddress
import os
from dataclasses import dataclass, fields


@dataclass(frozen=True)
class Config:
    analytics_dir: str = ""  # the folder that ingest writes
    listen: str = "127.0.0.1:8090"
    analytics_password: str = ""  # the operators' password

    @classmethod
    def from_env(cls, env: dict[str, str] | None = None) -> "Config":
        env = os.environ if env is None else env
        return cls(**{f.name: env[f.name.upper()] for f in fields(cls) if env.get(f.name.upper())})

    # ANCHOR: address
    def address(self) -> tuple[str, int]:
        """Where to listen. Raises SystemExit if a setting is missing or wrong, or if strangers could ask without a password."""
        if not self.analytics_dir:
            raise SystemExit("set ANALYTICS_DIR")
        host, _, port = self.listen.rpartition(":")
        host = host.strip("[]")  # [::1]:8090
        if not (port.isascii() and port.isdigit() and int(port) < 65536):
            raise SystemExit("LISTEN must be an address with a port, like 127.0.0.1:8090")
        if not self.analytics_password and not loopback(host):
            raise SystemExit("set ANALYTICS_PASSWORD, or LISTEN on this machine only, like 127.0.0.1:8090")
        return host, int(port)
    # ANCHOR_END: address


def loopback(host: str) -> bool:
    try:
        return host == "localhost" or ipaddress.ip_address(host).is_loopback
    except ValueError:  # another name, or none: ":8090" means everybody
        return False
