#!/bin/bash
# Benchmark the served model before any agent runs: concurrency 1, 32, 64, 100 at ~2k in / 1k out.
#   sudo HC_MODEL_KEY_FILE=/etc/hc/model-key bash bench.sh OUT_DIR
set -euo pipefail
OUT=${1:?out dir}; mkdir -p $OUT; KEY=$(cat "${HC_MODEL_KEY_FILE:?}")
for C in 1 32 64 100; do
  N=$(( C*4 > 32 ? C*4 : 32 ))
  docker exec -e OPENAI_API_KEY="$KEY" vllm vllm bench serve --backend openai-chat --endpoint /v1/chat/completions \
    --base-url http://127.0.0.1:8000 --model qwen --tokenizer /models/Qwen3.8-27B-FP8 \
    --dataset-name random --random-input-len 2048 --random-output-len 1024 --ignore-eos \
    --max-concurrency $C --num-prompts $N --percentile-metrics ttft,tpot,itl,e2el --metric-percentiles 50,95,99 \
    --save-result --result-dir /tmp/bench --result-filename c$C.json 2>&1 | tee $OUT/c$C.txt
  docker cp vllm:/tmp/bench/c$C.json $OUT/c$C.json
  curl -s -H "Authorization: Bearer $KEY" localhost:8000/metrics | grep -E '^vllm:(kv_cache_usage_perc|gpu_cache_usage_perc|num_requests_waiting|spec_decode)' > $OUT/c$C.metrics || true
done
nvidia-smi --query-gpu=name,memory.used,memory.total,power.draw --format=csv | tee $OUT/nvidia-smi.csv
