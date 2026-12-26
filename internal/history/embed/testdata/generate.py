"""Writes the reference files of the embed tests with Hugging Face's own code.

    python -m venv venv && venv/bin/pip install torch transformers tokenizers
    venv/bin/python generate.py [DIRECTORY OF BAAI/bge-small-en-v1.5]

Always: tiny.safetensors and tiny-vocab.txt, a random two-layer BERT, and tiny.json, the
tokens and vectors transformers gives the texts below with it. With the real model's
directory (vocab.txt and model.safetensors): bge-small.json, the same for that model.
"""

import base64
import json
import pathlib
import string
import sys

import torch
import transformers
from safetensors.torch import load_file, save_file
from tokenizers import BertWordPieceTokenizer

here = pathlib.Path(__file__).parent
TEXTS = [
    "a",
    "",
    "   \n\t ",
    "Why did we keep the queue in PostgreSQL instead of Redis?",
    "Não vamos usar o serviço de fila: a decisão é manter tudo no banco. Ação, coração, pinguim, às 14h.",
    "Decomposed accents: na\u0303o, cafe\u0301; composed: não, café. İstanbul, Straße, ΑΣ",
    "Ship it 🚀👩‍💻 then rest 😴… ok ✅ 1️⃣",
    "func (s *Store) Get(id int64) (*Turn, error) {\n\treturn s.byID[id], nil // O(1)\n}",
    "SELECT * FROM turns WHERE id >= 42 AND name LIKE '%_x' -- why?",
    "日本語のテキスト and 中文 mixed, 한국어 too",
    "zero\u200bwidth\u200d joiner, soft\u00adhyphen, nbsp\u00a0here, bell\u0007, replacement \ufffd, null \u0000 end",
    "https://example.test/a_b/c-d?e=f#g “quoted” — dash – 50€ £5 ½ x² ™",
    "supercalifragilistic" * 6,
    "word " * 700,
    "decisão, " * 300,
]


def tiny_vocabulary():
    words = "the a we to in why did keep use queue decision no not nao de o e func return error word is it".split()
    letters = string.ascii_lowercase + string.digits
    marks = string.punctuation + "“”—–…€£½²™"
    pieces = [f"##{c}" for c in letters + "²"] + ["##ing", "##ed", "##cao", "##ao", "##er", "##ion"]
    return list(dict.fromkeys(["[PAD]", "[UNK]", "[CLS]", "[SEP]", *letters, *marks, *words[2:], *pieces, "日", "本", "中", "α", "##σ"]))


def reference(tokenizer, model, limit):
    tokenizer.no_padding()
    tokenizer.no_truncation()
    out = []
    for text in TEXTS:
        ids = tokenizer.encode(text).ids
        ids = ids if len(ids) <= limit else ids[: limit - 1] + ids[-1:]
        with torch.no_grad():
            first = model(input_ids=torch.tensor([ids])).last_hidden_state[0, 0]
        vector = (first / first.norm()).numpy().astype("<f4").tobytes()
        out.append({"text": text, "ids": ids, "vector": base64.b64encode(vector).decode()})
    return out


def write(name, rows):
    (here / name).write_text(json.dumps(rows, ensure_ascii=True, indent=0) + "\n")


def bert(**shape):
    return transformers.BertModel(
        transformers.BertConfig(attn_implementation="eager", **shape), add_pooling_layer=False
    ).eval()


torch.manual_seed(20261226)
vocabulary = tiny_vocabulary()
(here / "tiny-vocab.txt").write_text("\n".join(vocabulary) + "\n")
tiny = bert(vocab_size=len(vocabulary), hidden_size=32, num_hidden_layers=2, num_attention_heads=4,
            intermediate_size=64, max_position_embeddings=128)
# The initial weights are so small that every layer is nearly linear: spread them to use all of the maths.
with torch.no_grad():
    for name, weight in tiny.named_parameters():
        if weight.dim() == 2:
            weight.mul_(12)
        elif name.endswith("bias"):
            weight.normal_(0, 0.3)
save_file({k: v.contiguous() for k, v in tiny.state_dict().items() if v.is_floating_point()}, here / "tiny.safetensors")
write("tiny.json", reference(BertWordPieceTokenizer(str(here / "tiny-vocab.txt"), lowercase=True), tiny, 128))

if len(sys.argv) > 1:
    real = pathlib.Path(sys.argv[1])
    model = bert(vocab_size=30522, hidden_size=384, num_hidden_layers=12, num_attention_heads=12,
                 intermediate_size=1536, max_position_embeddings=512)
    model.load_state_dict({k: v for k, v in load_file(real / "model.safetensors").items() if k in model.state_dict()})
    write("bge-small.json", reference(BertWordPieceTokenizer(str(real / "vocab.txt"), lowercase=True), model, 512))
