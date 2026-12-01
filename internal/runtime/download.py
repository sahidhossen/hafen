"""Download a Hugging Face model revision into the weight cache once.

Files are fetched into one huggingface_hub cache shared by every pod on the
volume. Its per-file locks make racing pods wait for a single download, and a
pod that restarts resumes the partial file. The snapshot is then hard linked
into a temporary directory next to MODEL_PATH and renamed into place, so a
reader never sees a partial copy and the weights sit on disk only once.
"""

import os
import shutil
import socket
import sys
import time

from huggingface_hub import list_repo_files, snapshot_download

MARKER = ".hafen-complete"
TMP_PREFIX = ".download-"
# Linking a snapshot takes seconds, so an older temporary directory belongs to
# a pod that died between download and rename.
STALE_AFTER_SECONDS = 3600

# Formats vLLM never loads: original checkpoints and other frameworks' weights.
IGNORE = ["original/*", "*.pth", "*.gguf", "*.onnx", "*.msgpack", "*.h5", "*.ot"]
# PyTorch pickles vLLM falls back to only when a repo has no safetensors.
PICKLES = ["*.bin", "*.pt"]


def ignore_patterns(model_id, revision):
    files = list_repo_files(model_id, revision=revision)
    if any(f.endswith(".safetensors") for f in files):
        return IGNORE + PICKLES
    return IGNORE


def remove_stale(parent):
    cutoff = time.time() - STALE_AFTER_SECONDS
    for name in os.listdir(parent):
        path = os.path.join(parent, name)
        try:
            if name.startswith(TMP_PREFIX) and os.path.getmtime(path) < cutoff:
                print(f"removing stale {path}")
                shutil.rmtree(path, ignore_errors=True)
        except OSError:
            pass


def link_tree(src, dst):
    for root, _, files in os.walk(src):
        target_dir = os.path.join(dst, os.path.relpath(root, src))
        os.makedirs(target_dir, exist_ok=True)
        for name in files:
            blob = os.path.realpath(os.path.join(root, name))
            target = os.path.join(target_dir, name)
            try:
                os.link(blob, target)
            except OSError:
                # A volume without hard links costs a second copy on disk.
                shutil.copy2(blob, target)


def main():
    dest = os.environ["MODEL_PATH"]
    model_id = os.environ["MODEL_ID"]
    revision = os.environ["MODEL_REVISION"]
    cache_dir = os.environ["HF_HUB_CACHE"]

    if os.path.exists(os.path.join(dest, MARKER)):
        print(f"{model_id}@{revision} is cached in {dest}, skipping download")
        return 0
    # Hafen only renames a version into place with its marker inside, so this
    # was filled by hand, maybe still in progress: serving it could load half
    # a model, and downloading over it can never succeed.
    if os.path.isdir(dest) and os.listdir(dest):
        print(
            f"{dest} holds files but no {MARKER} marker. Create {os.path.join(dest, MARKER)} "
            f"once the weights are complete, or delete {dest} to download {model_id}@{revision}",
            file=sys.stderr,
        )
        return 1

    parent = os.path.dirname(dest)
    os.makedirs(parent, exist_ok=True)
    remove_stale(parent)

    print(f"downloading {model_id}@{revision} into {cache_dir}")
    snapshot = snapshot_download(
        repo_id=model_id,
        revision=revision,
        cache_dir=cache_dir,
        ignore_patterns=ignore_patterns(model_id, revision),
    )

    # The pod name is unique, and a restarted init container keeps it, so a
    # retry removes its own leftovers without touching another pod's.
    tmp = os.path.join(parent, f"{TMP_PREFIX}{os.path.basename(dest)}-{socket.gethostname()}")
    shutil.rmtree(tmp, ignore_errors=True)
    try:
        link_tree(snapshot, tmp)
        open(os.path.join(tmp, MARKER), "w").close()
        # rename fails when dest is a directory that is not empty, which is
        # how a pod that lost the race finds out.
        os.rename(tmp, dest)
    except Exception:
        shutil.rmtree(tmp, ignore_errors=True)
        if not os.path.exists(os.path.join(dest, MARKER)):
            raise
        print(f"another pod cached {model_id}@{revision} first, using its copy")
        return 0
    print(f"cached {model_id}@{revision} in {dest}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
