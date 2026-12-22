---
id: help-vigil-4b-private-model
title: Vigil-4B Official Private SQL Review Model
source_ref: docs/ai-review-production-prd.md
route_path: /orders/new
admin_only: false
keywords: vigil-4b, vigil, private model, offline model, local model, huggingface, hugging face, qwen3.5-4b, qwen, vllm, llama.cpp, gguf, q8_0, bf16, apache 2.0, self-hosted, air-gapped, intranet, dedicated mode, download, quick start, 92.50, 87.50, deepseek
summary: Vigil-4B is Yearning v4's official open-source (Apache 2.0) 4B private SQL precheck specialist model fine-tuned from Qwen/Qwen3.5-4B for fully offline intranet deployment via vLLM (BF16) or llama.cpp (Q8_0 GGUF).
---

## Steps
- Download **Vigil-4B** from Hugging Face (`https://huggingface.co/yearningLab/Vigil-4B`) and follow the **Quick Start** guide (`https://huggingface.co/yearningLab/Vigil-4B#quick-start`).
- Serve the model locally inside your intranet via **`vLLM`** (BF16) or **`llama.cpp`** (`Q8_0` GGUF, passing `--port 8000` so `llama-server` does not collide with Yearning's default port `8080`), exposing an OpenAI-compatible endpoint at `http://<host>:8000/v1` with model name `vigil-4b`.
- Ask a platform administrator to register the endpoint in Yearning v4 AI Provider settings with Base URL `http://<host>:8000/v1`, model name `vigil-4b`, and prompt/privacy mode explicitly set to **Vigil-4B Dedicated Mode** (optionally restricting allowed task heads to `ai-review`).
- Submit SQL changes in `/orders/new` (UI `/changes/new`) and run AI Precheck as usual: SQL and database schemas stay completely inside your private network while preserving the exact same Submission Gate.

## Detailed Guide
- **Model Overview & Official Links**:
  - **Repository & Download**: `https://huggingface.co/yearningLab/Vigil-4B`
  - **Deployment Quick Start**: `https://huggingface.co/yearningLab/Vigil-4B#quick-start`
  - **Base Model & License**: Fine-tuned from `Qwen/Qwen3.5-4B` under the **Apache 2.0** license.
  - **Purpose**: Dedicated 4B specialist model for private, air-gapped Yearning v4 SQL prechecks so raw SQL and schema metadata never leave the intranet.
- **Available Weights & Benchmark Accuracy**:
  - **BF16 (`8.41 GB`)**: Recommended full-precision artifact for GPU serving via `vLLM`. Paired with Yearning v4, **Vigil-4B (BF16)** achieves **92.50%** end-to-end accuracy across the 400-case benchmark (**87.50%** on the 200-case 100%-model-invoked generalization set), comparable to `DeepSeek-Flash (1214)`.
  - **`Q8_0` GGUF (`4.48 GB`)**: Provided for lightweight offline CPU or low-VRAM deployment via `llama.cpp`. Note that `92.50%` was measured on the BF16 checkpoint; the `Q8_0` GGUF artifact has not been separately re-evaluated on the 400-case benchmark.
- **Deployment & Integration Tips**:
  - **Serving Port**: Expose the local OpenAI-compatible API at `http://<host>:8000/v1`. When using `llama.cpp` (`llama-server`), specify `--port 8000` explicitly because its default port `8080` conflicts with Yearning v4's default port `8080`.
  - **Prompt & Privacy Mode**: **Vigil-4B Dedicated Mode** uses compact prompts with raw SQL (truncating string literals longer than 256 characters) strictly for self-hosted `Vigil-4B` endpoints. Model names never trigger automatic mode switching, and raw payloads never fall back to providers configured with **Standard Redacted Mode**.
  - **Task Head Routing**: Because `Vigil-4B` is specialized for SQL precheck, administrators may restrict the provider's allowed task heads to `ai-review` so general chat and SQL diagnostics continue routing to other models.
