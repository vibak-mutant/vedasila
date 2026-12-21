# Embedding benchmarks

Two experiments answer different questions. The public CPU example measures
dense document ranking. The historical GPU trial measured whether an agent
returned a verified answer. Do not compare their percentages.

## Reproduce the CPU example

Use a Linux x86-64 host with Python 3.13, curl and a virtual environment. Run
from the repository root. The optional benchmark downloads about 431 MB of
model artifacts plus Python packages. No model weights ship with the engine.
Review the upstream model cards and license terms before downloading.

```bash
set -eu
work=$(mktemp -d)
python3 -m venv "$work/env"
py="$work/env/bin/python"
"$py" -m pip install numpy==2.3.5 tokenizers==0.22.1 onnxruntime==1.23.2
export OMP_NUM_THREADS=1 OPENBLAS_NUM_THREADS=1
for size in base small; do
  case "$size" in
    base) revision=1ec9243030a27d1a115d5c340572074c125b58b2 ;;
    small) revision=761b726dd34fb83930e26aab4e9ac3899aa1fa78 ;;
  esac
  model="$work/$size"
  mkdir "$model"
  url="https://huggingface.co/Xenova/multilingual-e5-$size/resolve/$revision"
  curl -fsSL "$url/tokenizer.json" -o "$model/tokenizer.json"
  curl -fsSL "$url/onnx/model_quantized.onnx" -o "$model/model_quantized.onnx"
  "$py" scripts/benchmarks/cpu.py "$size" "$model"
done
printf 'Benchmark files are in %s\n' "$work"
```

The [driver](../scripts/benchmarks/cpu.py) checks SHA-256 digests before loading
each [base](https://huggingface.co/Xenova/multilingual-e5-base) or
[small](https://huggingface.co/Xenova/multilingual-e5-small) model. It uses
ONNX Runtime's CPU provider with one intra-op and one inter-op thread. It
embeds each of the three [demo files](../examples/demo-repo/docs/) as one
passage and each [labelled query](../cmd/vedasila/testdata/search_golden.json)
as a query, using the E5 prefixes, a 512-token limit, mean pooling and L2
normalization. Exact cosine ranking breaks ties by filename.

The initial pass scores each of six labelled queries once and warms the model.
The two queries without a gold document are excluded because this benchmark
has no abstention threshold. Each subsequent pass runs the six queries in
file order. Twenty passes measure tokenization, embedding and ranking at
concurrency one. Percentiles use the nearest rank among successful requests.
Setup, indexing and warm-up errors abort the run. Timed errors produce a
nonzero exit code and appear in the JSON result.

### Example CPU run

Linux, AMD EPYC 7452, Python 3.13.5, quantized ONNX models, one process per
model. The host was shared. These are illustrative measurements.

| Model | Hits at 1 | MRR | Index ms | Peak RSS KiB | p50 ms | p95 ms | Errors |
| --- | --- | ---: | ---: | ---: | ---: | ---: | --- |
| Multilingual E5 base | 6/6 | 1.00 | 418.362 | 810556 | 26.159 | 28.356 | 0/120 |
| Multilingual E5 small | 6/6 | 1.00 | 122.701 | 562328 | 7.839 | 8.625 | 0/120 |

Index time includes the first inference and building the dense matrix after
model loading. The 768- and 384-dimensional float32 matrices occupied 9,216
and 4,608 bytes respectively. Peak RSS includes Python, the model and runtime.
This tiny English fixture checks the measurement pipeline. It cannot establish
a quality winner or predict production capacity. For deployment decisions
repeat on representative documents through your actual model server and
measure full indexing, PostgreSQL, hybrid search, reranking and MCP separately.

## Historical GPU agent evaluation

A private evaluation used a Quadro RTX 6000 (24 GiB) with five independent
indexes over the same 13,215 fragments and 12,056 headings. Each profile ran
the same 22 scenarios in separate sessions, for 110 sessions overall. The
table gives the final audited scores. Five initially accepted answers were
rejected during independent source verification.

| Embedding profile | Verified outcomes | Share |
| --- | ---: | ---: |
| Multilingual E5 base | 6/22 | 27.3% |
| EmbeddingGemma 2 | 7/22 | 31.8% |
| Qwen3 Embedding 0.6B | 6/22 | 27.3% |
| Qwen3 Embedding 4B | 5/22 | 22.7% |
| Qwen3 Embedding 8B | 5/22 | 22.7% |

The paired difference for Gemma versus E5 base was +4.5 percentage points
with a reported 95% interval from −9.1 to +18.2 points. The interval includes
zero. Each profile handled three of four abstention scenarios correctly.
Only 90 of 120 attempted searches reached MCP because repository validation
rejected the rest. The agent did not independently call `read_section` during
the main trial. A separate guided diagnostic showed that a revision-pinned
section read could resolve a question after retrieval.

These outcomes include tool selection, source verification and answer generation.
They cannot be read as embedding recall or used to choose a CPU default.
The original corpus and traces remain private, so the historical trial cannot
be reproduced from this repository. For a functional test of the search and
section-reading path, see the [integration examples](../examples/README.md).
