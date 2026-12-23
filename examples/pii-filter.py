#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.10"
# dependencies = ["onnxruntime>=1.20,<2", "tokenizers>=0.20,<1", "huggingface-hub>=0.26,<2", "numpy>=2,<3"]
# ///
"""A redaction filter for agentlog that finds names and addresses with a small local model.

    [[redact.filters]]
    name = "pii-model"
    command = "uv run --quiet ~/.config/agentlog/pii-filter.py"

The model is PrivAiTe PII MiniLM (BSD-3-Clause, 135 MB, 11 European languages). It is
downloaded once and then runs on the CPU. Nothing leaves this machine.

PII_KINDS chooses what to replace (default: person,address). Also possible: location, organization,
contact, date_of_birth, date, age, demographic, gov_id, financial, network_id, record_id. The kinds
made of numbers often match timestamps and ticket numbers; the "pii" preset is better for those.
PII_MIN is how sure the model must be of a word, from 0 to 1 (default 0.8). The words next to it
need much less, so that a last name goes with the first.
"""
import json, os, re, sys
from concurrent.futures import ThreadPoolExecutor

import numpy as np
import onnxruntime as ort
from huggingface_hub import hf_hub_download
from tokenizers import Tokenizer

REPO, REVISION = "crp4222/privaite-pii-minilm", "e5f6a01d465c9a2489a74a95ff1151359b759213"
KINDS = set(os.environ.get("PII_KINDS", "person,address").upper().replace(" ", "").split(","))
MIN = float(os.environ.get("PII_MIN", "0.8"))
NEXT = min(MIN, 0.2)
EMAIL = re.compile(r"[\w.+-]+@[\w-]+\.[\w.-]+")
WINDOW, STRIDE = 256, 64
THREADS = max(1, (os.cpu_count() or 2) // 2)


def load(name):
    try:
        return hf_hub_download(REPO, name, revision=REVISION, local_files_only=True)
    except Exception:
        return hf_hub_download(REPO, name, revision=REVISION)


tokenizer = Tokenizer.from_file(load("tokenizer.json"))
tokenizer.enable_truncation(WINDOW, stride=STRIDE)
tokenizer.no_padding()
labels = {int(k): v for k, v in json.load(open(load("config.json")))["id2label"].items()}
options = ort.SessionOptions()
options.log_severity_level = 3
options.intra_op_num_threads = 1  # each thread of the pool runs one window
pool = ThreadPoolExecutor(THREADS)
session = ort.InferenceSession(load("onnx/model_int8.onnx"), options, providers=["CPUExecutionProvider"])
kind_of = [labels[i][2:] if labels[i] != "O" else "" for i in range(len(labels))]
wanted = np.array([k in KINDS for k in kind_of])


def predict(window):
    """The label of every token of a window, and how sure it is that the token is to be replaced."""
    ids = np.array([window.ids], np.int64)
    logits = session.run(None, {"input_ids": ids, "attention_mask": np.ones_like(ids)})[0][0]
    p = np.exp(logits - logits.max(-1, keepdims=True))
    return np.where(wanted, logits, -np.inf).argmax(-1), p[:, wanted].sum(-1) / p.sum(-1)


def redact(text, windows, predictions):
    best = {}  # a token in two windows counts where it is further from the edge
    for w, (label, p) in zip(windows, predictions):
        for k, (start, end) in enumerate(w.offsets):
            edge = min(k, len(w.offsets) - 1 - k)
            if start < end and (start not in best or edge > best[start][0]):
                best[start] = (edge, end, kind_of[label[k]], p[k])
    spans = []
    for start, (_, end, kind, p) in sorted(best.items()):
        if p < NEXT:
            continue
        if spans and spans[-1][2] == kind and not text[spans[-1][1] : start].strip():
            spans[-1][1] = end  # a first and a last name are one person
            spans[-1][3] = max(spans[-1][3], p)
        else:
            spans.append([start, end, kind, p])
    out, last = [], 0
    for start, end, kind, p in spans:
        if p < MIN:
            continue
        # Take whole words, and leave names that are part of code, a path or a marker.
        while start > last and text[start - 1].isalnum():
            start -= 1
        while end < len(text) and text[end].isalnum():
            end += 1
        found = text[start:end]
        around = text[max(0, start - 1) : start] + text[end : end + 1]
        if start < last or not found.strip() or (kind == "PERSON" and (re.search(r"[_/\\$={}()<>]|\d", found) or re.search(r"[_/\\$@=.\-]\w?$|^[_/\\$@.\-]", around) and not around.endswith("."))):
            continue
        found_start = start + len(found) - len(found.lstrip())
        out += [text[last:found_start], f"[REDACTED:{kind.lower()}]"]
        last = start + len(found.rstrip())
    return "".join(out) + text[last:]


def lines():
    """Every line that is waiting, so that they go through the model together."""
    pending = b""
    while chunk := os.read(0, 1 << 20):
        *whole, pending = (pending + chunk).split(b"\n")
        if whole:
            yield [json.loads(x) for x in whole if x.strip()]


for texts in lines():
    windows, owner = [], []
    for i, text in enumerate(texts):
        if not re.search(r"[^\W\d_]{2}", text):
            continue  # no words
        # The model misses a name next to an email address, so it sees "x" there.
        enc = tokenizer.encode(EMAIL.sub(lambda m: "x" * len(m[0]), text))
        for w in [enc, *enc.overflowing]:
            windows.append(w)
            owner.append(i)
    predictions = pool.map(predict, windows)
    groups = {}
    for w, p, i in zip(windows, predictions, owner):
        groups.setdefault(i, ([], []))
        groups[i][0].append(w)
        groups[i][1].append(p)
    for i, text in enumerate(texts):
        print(json.dumps(redact(text, *groups[i]) if i in groups else text, ensure_ascii=False))
    sys.stdout.flush()
