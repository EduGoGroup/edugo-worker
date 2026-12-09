"""Tests unitarios para `scripts/e2e/material/ollama_double.py`. Sin Docker ni red.

Los de `engine_cases.py` y de los ayudantes de `run.py` viven en `test_engine_cases.py`.
"""
import http.client
import json
import os
import sys
import unittest
import urllib.error
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import e2e_env  # noqa: E402
from material.ollama_double import OllamaDouble, QUESTION_TYPES, _classify_generate  # noqa: E402

_DIRECT_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def _post_json(url, path, body):
    req = urllib.request.Request(
        url + path,
        data=json.dumps(body).encode("utf-8"),
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    try:
        with _DIRECT_OPENER.open(req, timeout=5) as resp:
            return resp.status, json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as err:
        body = err.read().decode("utf-8")
        err.close()
        return err.code, body


def _get_json(url, path):
    try:
        with _DIRECT_OPENER.open(url + path, timeout=5) as resp:
            return resp.status, json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as err:
        body = json.loads(err.read().decode("utf-8"))
        err.close()
        return err.code, body


def _propose_schema(qtype):
    return {
        "type": "object",
        "properties": {
            "candidates": {
                "type": "array",
                "items": {
                    "type": "object",
                    "properties": {
                        "version": {"type": "integer"},
                        "question_type": {"type": "string", "enum": [qtype]},
                        "question_text": {"type": "string"},
                    },
                    "required": ["version", "question_type", "question_text"],
                },
            }
        },
        "required": ["candidates"],
    }


class OllamaDoubleTest(unittest.TestCase):
    def setUp(self):
        self.double = OllamaDouble()
        self.url = self.double.start()
        self.addCleanup(self.double.stop)

    def test_identifies_all_call_kinds_and_counts_snapshot(self):
        st, ver = _get_json(self.url, "/api/version")
        self.assertEqual(st, 200)
        self.assertEqual(ver["version"], "0.34.4-double")
        self.assertEqual(_get_json(self.url, "/api/tags"), (200, {"models": []}))
        self.assertEqual(_get_json(self.url, "/api/ps"), (200, {"models": []}))

        # warmup
        st, out = _post_json(self.url, "/api/generate", {"model": "gemma4:e4b", "prompt": ""})
        self.assertEqual(st, 200)
        self.assertEqual(out["done_reason"], "load")

        # embed (vectores ortogonales deterministas)
        st, emb = _post_json(self.url, "/api/embed", {"model": "embeddinggemma", "input": ["alfa", "beta"]})
        self.assertEqual(st, 200)
        self.assertEqual(len(emb["embeddings"]), 2)
        dot = sum(a * b for a, b in zip(emb["embeddings"][0], emb["embeddings"][1]))
        self.assertEqual(dot, 0.0)

        # digest_summary + digest_ideas (chunk 0)
        chunk_prompt = "<<<\nEl ciclo del agua mueve la humedad.\n>>>"
        st, ds = _post_json(self.url, "/api/generate", {
            "model": "gemma4:e4b",
            "prompt": f"chunk_topic summary {chunk_prompt}",
            "format": "json",
            "options": {"temperature": 0.0, "num_predict": 512},
        })
        self.assertEqual(st, 200)
        ds_obj = json.loads(ds["response"])
        self.assertEqual(ds_obj["chunk_topic"], "Tema del trozo 0")

        st, di = _post_json(self.url, "/api/generate", {
            "model": "gemma4:e4b",
            "prompt": f"main_ideas secondary_ideas {chunk_prompt}",
            "format": "json",
            "options": {"temperature": 0.0, "num_predict": 768},
        })
        self.assertEqual(st, 200)
        di_obj = json.loads(di["response"])
        ideas_block = "\n".join(f"- {x}" for x in di_obj["main_ideas"])

        # todos los 5 propose_*
        for qt in QUESTION_TYPES:
            st, prop = _post_json(self.url, "/api/generate", {
                "model": "gemma4:e4b",
                "prompt": f"TEMA DEL TROZO:\n{ds_obj['chunk_topic']}\n\nIDEAS PRINCIPALES:\n{ideas_block}\n",
                "format": _propose_schema(qt),
                "options": {"temperature": 0.0, "num_predict": 1024},
            })
            self.assertEqual(st, 200)
            cands = json.loads(prop["response"])["candidates"]
            self.assertEqual(len(cands), 1)
            self.assertEqual(cands[0]["question_type"], qt)

        # verify_candidate
        st, verif = _post_json(self.url, "/api/generate", {
            "model": "gemma4:e4b",
            "prompt": f"IDEAS DEL MATERIAL:\n{ideas_block}",
            "format": {
                "type": "object",
                "properties": {"verdict": {"type": "string", "enum": ["supported", "unsupported"]}},
                "required": ["verdict"],
            },
            "options": {"temperature": 0.0, "num_predict": 256},
        })
        self.assertEqual(st, 200)
        self.assertEqual(json.loads(verif["response"])["verdict"], "supported")

        # judge_pair
        st, judge = _post_json(self.url, "/api/generate", {
            "model": "gemma4:e4b",
            "prompt": "ELEMENTO ESPERADO:\na\nFRAGMENTO:\nb",
            "format": {
                "type": "object",
                "properties": {
                    "feedback": {"type": "string"},
                    "score": {"type": "number"},
                    "verdict": {"type": "string", "enum": ["correct", "incorrect"]},
                },
                "required": ["verdict", "score", "feedback"],
            },
            "options": {"temperature": 0.0, "num_predict": 256},
        })
        self.assertEqual(st, 200)
        self.assertEqual(json.loads(judge["response"])["verdict"], "incorrect")

        # score_relevance
        st, rel = _post_json(self.url, "/api/generate", {
            "model": "gemma4:e4b",
            "prompt": "Forma exacta: {\"category\":\"central|peripheral|unanswerable\",\"rationale\":\"string\"}",
            "format": "json",
            "options": {"temperature": 0.0, "num_predict": 256},
        })
        self.assertEqual(st, 200)
        self.assertEqual(json.loads(rel["response"])["category"], "central")

        # prepare_question
        st, prep = _post_json(self.url, "/api/generate", {
            "model": "gemma4:e4b",
            "prompt": "question_intent main_ideas",
            "format": "json",
            "options": {"temperature": 0.0},
        })
        self.assertEqual(st, 200)
        self.assertEqual(json.loads(prep["response"])["question_type"], "open_ended")

        snap = self.double.snapshot()
        expected_counts = {
            "warmup": 1,
            "embed": 1,
            "digest_summary": 1,
            "digest_ideas": 1,
            "propose_multiple_choice": 1,
            "propose_multiple_select": 1,
            "propose_true_false": 1,
            "propose_short_answer": 1,
            "propose_open_ended": 1,
            "verify_candidate": 1,
            "judge_pair": 1,
            "score_relevance": 1,
            "prepare_question": 1,
        }
        self.assertEqual(snap["call_counts"], expected_counts)
        self.assertEqual(snap["total_calls"], sum(expected_counts.values()))
        propose_calls = [c for c in snap["calls"] if c["kind"].startswith("propose_")]
        self.assertTrue(all(c["chunk_idx"] == 0 for c in propose_calls))
        self.assertEqual(propose_calls[0]["num_predict"], 1024)
        self.assertEqual(propose_calls[0]["model"], "gemma4:e4b")

    def _digest_chunk(self, text):
        st, ds = _post_json(self.url, "/api/generate", {
            "model": "gemma4:e4b",
            "prompt": f"chunk_topic summary <<<\n{text}\n>>>",
            "format": "json",
            "options": {"temperature": 0.0},
        })
        self.assertEqual(st, 200)
        return json.loads(ds["response"])["chunk_topic"]

    def test_loop_injection_one_type_m8_and_five_types_m6(self):
        # M8: solo multiple_select falla en chunk 0; chunk 1 funciona normal.
        self.double.set_loop_chunk(0, types=["multiple_select"])
        topic0 = self._digest_chunk("texto chunk cero")
        topic1 = self._digest_chunk("texto chunk uno")

        for qt in QUESTION_TYPES:
            st, body = _post_json(self.url, "/api/generate", {
                "model": "gemma4:e4b",
                "prompt": f"TEMA DEL TROZO:\n{topic0}",
                "format": _propose_schema(qt),
                "options": {"temperature": 0.3, "seed": 7919},
            })
            if qt == "multiple_select":
                self.assertEqual(st, 500)
                self.assertIn("token repeat limit reached", body)
            else:
                self.assertEqual(st, 200)

        st, _ = _post_json(self.url, "/api/generate", {
            "model": "gemma4:e4b",
            "prompt": f"TEMA DEL TROZO:\n{topic1}",
            "format": _propose_schema("multiple_select"),
            "options": {"temperature": 0.0},
        })
        self.assertEqual(st, 200)

        # M6: types=None -> los 5 tipos fallan en chunk 0, chunk 1 sigue vivo.
        self.double.reset()
        self.double.set_loop_chunk(0, types=None)
        topic0 = self._digest_chunk("otro chunk cero")
        topic1 = self._digest_chunk("otro chunk uno")

        for qt in QUESTION_TYPES:
            st, body = _post_json(self.url, "/api/generate", {
                "model": "gemma4:e4b",
                "prompt": f"TEMA DEL TROZO:\n{topic0}",
                "format": _propose_schema(qt),
                "options": {"temperature": 0.0},
            })
            self.assertEqual(st, 500)
            self.assertIn("token repeat limit reached", body)

        for qt in QUESTION_TYPES:
            st, _ = _post_json(self.url, "/api/generate", {
                "model": "gemma4:e4b",
                "prompt": f"TEMA DEL TROZO:\n{topic1}",
                "format": _propose_schema(qt),
                "options": {"temperature": 0.0},
            })
            self.assertEqual(st, 200)

    def test_drop_on_relevance_closes_socket_and_recovers_on_bring_up(self):
        self.double.set_drop_on_relevance(2)
        rel_req = {
            "model": "gemma4:e4b",
            "prompt": "central|peripheral|unanswerable",
            "format": "json",
            "options": {"temperature": 0.0},
        }

        # Llamada 1: éxito
        st, body = _post_json(self.url, "/api/generate", rel_req)
        self.assertEqual(st, 200)
        self.assertEqual(json.loads(body["response"])["category"], "central")

        # Llamada 2: cierra el socket en vuelo antes de responder
        with self.assertRaises((http.client.RemoteDisconnected, urllib.error.URLError, ConnectionResetError)):
            _post_json(self.url, "/api/generate", rel_req)

        # Mientras está abajo, /api/version falla con 503
        st_ver, _ = _get_json(self.url, "/api/version")
        self.assertEqual(st_ver, 503)
        self.assertFalse(self.double.snapshot()["up"])

        # bring_up() restaura /api/version y las llamadas siguientes
        self.double.bring_up()
        self.assertEqual(_get_json(self.url, "/api/version"), (200, {"version": "0.34.4-double"}))
        st2, body2 = _post_json(self.url, "/api/generate", rel_req)
        self.assertEqual(st2, 200)
        self.assertEqual(json.loads(body2["response"])["category"], "central")
        self.assertEqual(self.double.snapshot()["call_counts"]["score_relevance"], 3)

    def test_embed_places_pair_0_2_in_dedupe_gray_zone(self):
        st, emb = _post_json(
            self.url,
            "/api/embed",
            {"model": "embeddinggemma", "input": ["c0", "c1", "c2", "c3"]},
        )
        self.assertEqual(st, 200)
        vecs = emb["embeddings"]
        self.assertEqual(len(vecs), 4)

        def cos(a, b):
            dot = sum(x * y for x, y in zip(a, b))
            na = sum(x * x for x in a) ** 0.5
            nb = sum(x * x for x in b) ** 0.5
            return dot / (na * nb)

        self.assertAlmostEqual(cos(vecs[0], vecs[1]), 0.0, places=6)
        self.assertAlmostEqual(cos(vecs[0], vecs[2]), 0.80, places=6)
        self.assertAlmostEqual(cos(vecs[1], vecs[2]), 0.0, places=6)
        self.assertAlmostEqual(cos(vecs[0], vecs[3]), 0.0, places=6)
        self.assertAlmostEqual(cos(vecs[2], vecs[3]), 0.0, places=6)


GOLDEN_PATH = os.path.join(
    e2e_env.WORKER_ROOT, "internal", "llm", "ollama", "testdata", "request_bytes.golden.json"
)

# Expected kind for every /api/generate entry of the golden, keyed by its position (the
# names repeat: digest_chunk is both halves of the digest).
GOLDEN_EXPECTED = {
    0: ("generate_assessment", "unknown"),
    1: ("review_answer_short", "review_answer"),
    2: ("review_answer_open", "review_answer"),
    3: ("review_answer_retry", "review_answer"),
    4: ("prepare_question", "prepare_question"),
    5: ("judge_pair", "judge_pair"),
    6: ("check_criterion", "check_criterion"),
    7: ("extract_ideas", "unknown"),
    8: ("score_relevance", "score_relevance"),
    9: ("digest_chunk", "digest_summary"),
    10: ("digest_chunk", "digest_ideas"),
    11: ("digest_chunk_retry", "digest_summary"),
    12: ("digest_chunk_retry", "digest_ideas"),
    13: ("propose_multiple_choice", "propose_multiple_choice"),
    14: ("propose_multiple_choice_retry", "propose_multiple_choice"),
    15: ("propose_multiple_select", "propose_multiple_select"),
    16: ("propose_multiple_select_retry", "propose_multiple_select"),
    17: ("propose_true_false", "propose_true_false"),
    18: ("propose_true_false_retry", "propose_true_false"),
    19: ("propose_short_answer", "propose_short_answer"),
    20: ("propose_short_answer_retry", "propose_short_answer"),
    21: ("propose_open_ended", "propose_open_ended"),
    22: ("propose_open_ended_retry", "propose_open_ended"),
    23: ("verify_candidate", "verify_candidate"),
    24: ("verify_candidate_retry", "verify_candidate"),
}
GOLDEN_EMBED = {25}

# The golden has no short_answer preparation; these are the opening and the "Forma exacta"
# lines of buildPrepShortAnswerPrompt (internal/llm/prompt_prep.go), copied literally.
PREP_SHORT_ANSWER_PROMPT = (
    "Eres un preparador determinista de respuestas cortas. Descompones la RESPUESTA CANÓNICA "
    "(la que escribió el profesor) en ítems, para que otro modelo pueda comparar la respuesta "
    "del alumno contra ellos.\n\n"
    "- Forma exacta: {\"version\":1,\"question_type\":\"short_answer\",\"content_kind\":"
    "\"list|number|date|term|free\",\"items\":[\"…\"],\"items_verbatim\":[\"…\"],\"unit\":null}.\n"
    "PREGUNTA:\n¿Capital de Chile?\n\nRESPUESTA CANÓNICA (texto del profesor a descomponer):\nSantiago\n"
)


def _load_golden():
    with open(GOLDEN_PATH, encoding="utf-8") as fh:
        return json.load(fh)


class GoldenClassificationTest(unittest.TestCase):
    """Every real request of the golden lands in its kind, material and lanes alike."""

    def test_every_golden_entry_has_its_kind(self):
        golden = _load_golden()
        self.assertEqual(set(range(len(golden))), set(GOLDEN_EXPECTED) | GOLDEN_EMBED,
                         "a golden entry without an expected kind: add it to GOLDEN_EXPECTED")
        for idx in GOLDEN_EMBED:
            self.assertEqual(golden[idx]["path"], "/api/embed")
        for idx, (name, kind) in sorted(GOLDEN_EXPECTED.items()):
            entry = golden[idx]
            with self.subTest(idx=idx, name=name):
                self.assertEqual(entry["name"], name)
                self.assertEqual(entry["path"], "/api/generate")
                got, _ = _classify_generate(json.loads(entry["body"]))
                self.assertEqual(got, kind)

    def test_open_ended_preparation_is_not_digest_ideas(self):
        payload = json.loads(_load_golden()[4]["body"])
        self.assertIn("main_ideas", payload["prompt"])
        self.assertIn("secondary_ideas", payload["prompt"])
        self.assertEqual(_classify_generate(payload), ("prepare_question", "open_ended"))

    def test_short_answer_preparation(self):
        payload = {"model": "m", "prompt": PREP_SHORT_ANSWER_PROMPT, "format": "json"}
        self.assertEqual(_classify_generate(payload), ("prepare_question", "short_answer"))

    def test_review_short_schema_equals_judge_pair_and_prompt_decides(self):
        golden = _load_golden()
        review, judge = json.loads(golden[1]["body"]), json.loads(golden[5]["body"])
        self.assertEqual(review["format"], judge["format"])
        self.assertEqual(_classify_generate(review)[0], "review_answer")
        self.assertEqual(_classify_generate(judge)[0], "judge_pair")

    def test_double_answers_review_and_preparation_with_valid_shapes(self):
        golden = _load_golden()
        with OllamaDouble() as double:
            for idx in (1, 2):
                st, out = _post_json(double.url, "/api/generate", json.loads(golden[idx]["body"]))
                self.assertEqual(st, 200)
                body = json.loads(out["response"])
                self.assertEqual(set(body), {"verdict", "score", "feedback"})
                self.assertIn(body["verdict"], ("correct", "partial", "incorrect"))
            st, out = _post_json(double.url, "/api/generate", json.loads(golden[4]["body"]))
            self.assertEqual(st, 200)
            prep = json.loads(out["response"])
            self.assertEqual(prep["question_type"], "open_ended")
            self.assertTrue(prep["question_intent"] and prep["main_ideas"])
            st, out = _post_json(double.url, "/api/generate",
                                 {"model": "m", "prompt": PREP_SHORT_ANSWER_PROMPT, "format": "json"})
            self.assertEqual(st, 200)
            prep = json.loads(out["response"])
            self.assertEqual(prep["question_type"], "short_answer")
            self.assertEqual(len(prep["items"]), len(prep["items_verbatim"]))
            self.assertEqual(
                double.snapshot()["call_counts"], {"review_answer": 2, "prepare_question": 2}
            )


if __name__ == "__main__":
    unittest.main()
