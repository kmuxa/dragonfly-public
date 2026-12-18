"""Modal deploy shim — Modal only deploys Python apps, so this wraps the Docker image.

    modal secret create dragonfly --from-dotenv .env   # PUBLIC_URL=https://<workspace>--dragonfly.modal.run
    modal deploy deploy/modal_app.py
"""

import subprocess
from pathlib import Path

import modal

ROOT = Path(__file__).resolve().parent.parent

image = modal.Image.from_dockerfile(
    ROOT / "Dockerfile",
    context_dir=ROOT,
    add_python="3.12",
    build_args={"RUN_AS": "root"},
).entrypoint([])

app = modal.App("dragonfly")


@app.function(
    image=image,
    secrets=[modal.Secret.from_name("dragonfly")],
    cpu=0.25,
    memory=256,
    max_containers=1,  # one container keeps the free credits safe
    scaledown_window=300,  # stay warm 5 min after the last request
)
@modal.concurrent(max_inputs=100)
@modal.web_server(port=8000, startup_timeout=60, label="dragonfly")
def web():
    subprocess.Popen(["/app/entrypoint.sh"])
