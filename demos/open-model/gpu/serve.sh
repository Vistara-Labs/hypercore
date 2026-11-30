#!/bin/bash
# On the GPU VM (Ubuntu + NVIDIA driver + docker). Pull pinned weights once, then serve.
#   sudo HC_MODEL_KEY_FILE=/etc/hc/model-key bash serve.sh [pull|serve|stop]
set -euo pipefail
IMG=vllm/vllm-openai:v0.34.0                       # same digest as :latest on 2026-11-16 (FACT-CHECK.md section 5)
REPO=Qwen/Qwen3.8-27B-FP8; REV=c3a462cc3d38cf351f3b26cbd763469eeb74ef81
M=/models/Qwen3.8-27B-FP8
case "${1:-serve}" in
pull)
  docker pull $IMG && docker image inspect $IMG --format '{{index .RepoDigests 0}}' | tee /models/vllm-image-digest
  docker run --rm -v /models:/models --entrypoint sh $IMG -c "if command -v hf >/dev/null; then hf download $REPO --revision $REV --local-dir $M; else huggingface-cli download $REPO --revision $REV --local-dir $M; fi"
  echo "$REPO@$REV" > /models/model-revision; du -sh $M ;;
serve)
  KEY=$(cat "${HC_MODEL_KEY_FILE:?}")
  docker rm -f vllm 2>/dev/null || true
  # --env-file keeps the key out of `ps` and docker inspect's Args.
  # vLLM reads VLLM_API_KEY from the environment (same effect as --api-key, without the key in argv).
  printf 'VLLM_API_KEY=%s\n' "$KEY" > /run/vllm.env; chmod 600 /run/vllm.env
  SPECDEC=(--speculative-config '{"method":"mtp","num_speculative_tokens":'"${MTP:-2}"'}'); [ "${MTP:-2}" = 0 ] && SPECDEC=()
  docker run -d --name vllm --gpus all --ipc=host --env-file /run/vllm.env -e HF_HUB_OFFLINE=1 -p 8000:8000 -v /models:/models $IMG \
    $M --served-model-name qwen --host 0.0.0.0 --port 8000 \
    --max-model-len ${MAX_LEN:-32768} --max-num-seqs ${MAX_SEQS:-128} --gpu-memory-utilization 0.92 \
    --kv-cache-dtype fp8 --enable-prefix-caching --enable-chunked-prefill \
    "${SPECDEC[@]}" \
    --reasoning-parser qwen3 --enable-auto-tool-choice --tool-call-parser qwen3_coder \
    --limit-mm-per-prompt '{"image":1}'
  echo "waiting for /health"; until curl -sf localhost:8000/health >/dev/null; do sleep 5; done; echo ready ;;
stop) docker rm -f vllm ;;
esac
