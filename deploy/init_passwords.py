"""Generate local PostgreSQL credentials once, before first Compose startup."""
from pathlib import Path
import secrets

directory = Path(__file__).resolve().parents[1] / ".config" / ".postgres"
directory.mkdir(mode=0o700, exist_ok=True)
for name in ("admin", "bot", "reader"):
    path = directory / (name + ".txt")
    if not path.exists() or path.read_text(encoding="utf-8").strip() == "":
        with path.open("w", encoding="utf-8") as f:
            f.write(secrets.token_urlsafe(32))
