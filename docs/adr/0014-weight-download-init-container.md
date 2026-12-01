# 0014. Weights are downloaded by an init container into the cache

- Status: Accepted
- Date: 2026-12-01
- Extends [0009](0009-per-model-weight-cache-pvc.md)

## Context

ADR 0009 gives each model a PVC that holds its weights. Something has to fill it. vLLM can download a model itself, but into its own Hugging Face cache layout, while custom runtimes expect the weights at `MODEL_PATH`, `/models/hf/<org>/<name>/<revision>`. Pods of the same version start at the same time when they scale up, so two of them may find the cache empty together.

## Decision

Every stable and canary pod gets an init container, `download-weights`, that fills `/models/hf/<org>/<name>/<revision>` unless the directory holds a `.hafen-complete` marker. It runs `huggingface_hub.snapshot_download` into one Hub cache on the PVC, `/models/hub`, shared by every pod. The Hub's per-file locks make pods that start together wait for a single download instead of each fetching a copy, and a pod that is evicted mid-download leaves a partial file the next pod resumes. The init container then hard links the snapshot into a temporary directory next to the target, writes the marker and renames the directory into place, so the weights sit on disk once and readers never see a partial version. A rename onto a directory that is not empty fails, so the pod that loses a race drops its links and uses the winner's copy. Temporary directories older than an hour belong to dead pods and are removed. vLLM now serves from that directory too, with `HF_HUB_OFFLINE=1`, so both runtimes load from the same layout and the model server never downloads.

The download skips files vLLM never loads: `original/*`, `*.pth`, `*.gguf`, `*.onnx`, `*.msgpack`, `*.h5`, `*.ot`, and `*.bin` and `*.pt` when the repo has safetensors. A directory with files but no marker was filled by hand, maybe still in progress, so the init container fails with a message that asks for the marker instead of serving or overwriting it.

The init container requests and limits 500m CPU and 512Mi memory, enough to stream files to disk, so namespaces with a ResourceQuota admit the pod.

The init container runs the pinned vLLM CPU image, `vllm/vllm-openai-cpu:v0.34.0`, with `python3 -c` and a script embedded in the operator. That image is official, multi-arch, already ships `huggingface_hub`, and is on the node anyway for every vLLM CPU pod. The operator flag `--weight-downloader-image` replaces it; an empty value skips the download, for caches filled ahead of time and for the mock runtime in e2e tests.

An optional `spec.hfTokenSecretRef` selects a Secret key with a Hugging Face token. Only the init container gets it, as `HF_TOKEN`. It sits on the spec, not on the model source, because a promoted model is stored in status as source and revision only (ADR 0013) and would lose a token carried on the source.

## Options considered

- Let vLLM download on its own. No extra container, but custom runtimes get nothing, and the two layouts would hold the same weights twice.
- A small downloader image built from this repo. Smallest pull, but another image to build, sign and publish for every release.
- A generic Python image that installs `huggingface_hub` at start. Small, but needs PyPI at runtime and pins nothing the image does not.
- A lock file instead of rename. Simple, but a pod that dies holding the lock blocks every other pod.
- A private temporary directory per pod for the download itself. No shared state, but pods that start together each download a full copy, which fills a 20Gi cache, and an evicted pod's copy is never resumed.

## Consequences

The second pod of a version starts as fast as the disk allows. GPU nodes and nodes running only custom runtimes pull the vLLM CPU image once, which is a few gigabytes; the flag can point at a smaller image with `python3` and `huggingface_hub`. A pre-filled cache needs the marker file in each version directory. The directory is named after the revision as written, so a branch such as `main` is frozen at the commit of its first download; pin a commit or tag, or delete the directory, to move it. A volume without hard links stores the weights twice, once in the Hub cache and once in the version directory. The Hub's file locks only serialize pods that share the volume's filesystem, which a ReadWriteOnce PVC guarantees. A missing token Secret keeps pods in `CreateContainerConfigError` until it exists.
