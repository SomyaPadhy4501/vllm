#!/usr/bin/env bash
# Upload a model from Hugging Face to your S3 bucket, once, so GPU nodes
# never download from the internet.
#
#   scripts/publish-model.sh Qwen/Qwen3-32B-FP8 s3://my-model-bucket
#
# It pins the exact Hugging Face commit, writes SHA256SUMS (the vLLM pods
# check every file against it before loading), and uploads everything to
#   s3://my-model-bucket/models/<model>/<commit>/
# A model version is never overwritten: a new commit gets a new folder.
#
# Needs: the hf CLI (pip install -U huggingface_hub), s5cmd, AWS
# credentials that can write to the bucket, and HF_TOKEN for gated models.
# Run it on a machine with fast internet and enough disk (about 2x the
# model size), e.g. a small EC2 instance in the bucket's region.
set -euo pipefail
model=${1:?usage: publish-model.sh <hf-model> <s3://bucket>}
bucket=${2:?usage: publish-model.sh <hf-model> <s3://bucket>}

# The commit the model's main branch points at right now.
revision=$(python3 -c 'import sys; from huggingface_hub import model_info; print(model_info(sys.argv[1]).sha)' "$model")
dest="$bucket/models/$model/$revision"
echo "model $model, commit $revision"

if s5cmd ls "$dest/SHA256SUMS" >/dev/null 2>&1; then
  echo "already uploaded: $dest"
  exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
hf download "$model" --revision "$revision" --local-dir "$work/model"
rm -rf "$work/model/.cache"

(cd "$work/model" && find . -type f ! -name SHA256SUMS -printf '%P\n' | sort | xargs -d '\n' sha256sum > SHA256SUMS)

# Upload the weights first and SHA256SUMS last: a folder without
# SHA256SUMS is an unfinished upload, and the pods' check will fail on it.
s5cmd --numworkers 256 sync --exclude SHA256SUMS "$work/model/" "$dest/"
s5cmd cp "$work/model/SHA256SUMS" "$dest/SHA256SUMS"

echo
echo "uploaded. Put this in the Deployment's MODEL_URI:"
echo "  $dest"
