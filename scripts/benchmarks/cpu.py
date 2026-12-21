"""CPU-only dense retrieval on the public demo. See docs/benchmarks.md."""

import argparse
import hashlib
import json
import math
import resource
import sys
from pathlib import Path
from time import perf_counter

import numpy as np
import onnxruntime as ort
from tokenizers import Tokenizer

ROOT = Path(__file__).resolve().parents[2]
# Each entry pins the tokenizer and quantized model, in that order.
HASHES = {
    "base": ("62c24cdc13d4c9952d63718d6c9fa4c287974249e16b7ade6d5a85e7bbb75626",
             "df7a9a29309e3ad491e1783adf8baee710262cc06079c7cbab63c630277fac94"),
    "small": ("0b44a9d7b51c3c62626640cda0e2c2f70fdacdc25bbbd68038369d14ebdf4c39",
              "f80102d3f2a1229f387d3c81909990d8945513e347b0eab049f7de3c6f98c193"),
}


def load(model, directory):
    files = [directory / "tokenizer.json", directory / "model_quantized.onnx"]
    for path, expected in zip(files, HASHES[model]):
        with path.open("rb") as source:
            if hashlib.file_digest(source, "sha256").hexdigest() != expected:
                raise ValueError(f"Unexpected file digest: {path.name}")
    tokenizer = Tokenizer.from_file(str(files[0]))
    tokenizer.no_padding()
    tokenizer.enable_truncation(max_length=512)
    options = ort.SessionOptions()
    options.intra_op_num_threads = 1
    options.inter_op_num_threads = 1
    session = ort.InferenceSession(str(files[1]), options, providers=["CPUExecutionProvider"])
    inputs = {item.name for item in session.get_inputs()}

    def embed(text):
        tokens = tokenizer.encode(text)
        feed = {"input_ids": np.array([tokens.ids], dtype=np.int64),
                "attention_mask": np.array([tokens.attention_mask], dtype=np.int64)}
        if "token_type_ids" in inputs:
            feed["token_type_ids"] = np.array([tokens.type_ids], dtype=np.int64)
        # Single input without padding, so all tokens contribute.
        vector = session.run(["last_hidden_state"], feed)[0][0].mean(axis=0)
        norm = np.linalg.norm(vector)
        if not np.isfinite(norm) or norm == 0:
            raise ValueError("Invalid embedding")
        return vector / norm

    return embed


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("model", choices=HASHES)
    parser.add_argument("directory", type=Path)
    args = parser.parse_args()
    documents = {f.stem: f.read_text(encoding="utf-8") for f in
                 sorted((ROOT / "examples/demo-repo/docs").glob("*.md"))}
    cases = json.loads((ROOT / "cmd/vedasila/testdata/search_golden.json").read_bytes())
    labelled = [(case["q"], case["gold"]) for case in cases if case["gold"]]
    names = list(documents)
    if not labelled or any(len(gold) != 1 or gold[0] not in names for _, gold in labelled):
        raise ValueError("Expected one known document per labelled query")
    embed = load(args.model, args.directory)
    started = perf_counter()
    index = np.stack([embed("passage: " + text) for text in documents.values()])
    index_ms = (perf_counter() - started) * 1000

    def rank(query):
        return np.argsort(-(index @ embed("query: " + query)), kind="stable")

    ranks = []
    for query, gold in labelled:
        order = rank(query).tolist()
        ranks.append(1 + order.index(names.index(gold[0])))
    timings = []
    errors = 0
    for _ in range(20):
        for query, _ in labelled:
            started = perf_counter()
            try:
                rank(query)
            except Exception as exc:
                errors += 1
                if errors == 1:
                    print(type(exc).__name__, file=sys.stderr)
            else:
                timings.append((perf_counter() - started) * 1000)
    timings.sort()

    def percentile(fraction):
        return round(timings[math.ceil(len(timings) * fraction) - 1], 3) if timings else None

    print(json.dumps(dict(model=args.model, documents=len(names), dimensions=index.shape[1],
                          ranks=ranks, hits_at_one=ranks.count(1),
                          mrr=sum(1 / rank for rank in ranks) / len(ranks),
                          index_ms=round(index_ms, 3), vector_bytes=index.nbytes,
                          peak_rss_kib_linux=resource.getrusage(resource.RUSAGE_SELF).ru_maxrss,
                          attempts=len(timings) + errors, errors=errors,
                          p50_ms=percentile(.50), p95_ms=percentile(.95))))
    return int(errors > 0)


if __name__ == "__main__":
    sys.exit(main())
