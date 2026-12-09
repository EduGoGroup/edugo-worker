"""Tests unitarios para `scripts/e2e/material/ollama_double.py`, `engine_cases.py` y `run.py`. Sin Docker ni red."""
import contextlib
import http.client
import json
import os
import sys
import tempfile
import types
import unittest
from unittest import mock
import urllib.error
import urllib.request

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import e2e_env  # noqa: E402
from material import engine_cases, run as mat_run  # noqa: E402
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


class M7HelpersTest(unittest.TestCase):
    def test_forbidden_after_resume(self):
        for kind in ("digest_summary", "digest_ideas", "verify_candidate", "embed", "judge_pair"):
            self.assertTrue(engine_cases.is_forbidden_after_resume(kind), kind)
        for qt in QUESTION_TYPES:
            self.assertTrue(engine_cases.is_forbidden_after_resume(f"propose_{qt}"), qt)
        for kind in ("prepare_question", "review_answer", "score_relevance", "warmup"):
            self.assertFalse(engine_cases.is_forbidden_after_resume(kind), kind)

    def test_unscored_live_candidates(self):
        rows = [
            {"id": "a", "status": "candidate", "score": 0.9},
            {"id": "b", "status": "candidate", "score": None},
            {"id": "c", "status": "merged", "score": None},
            {"id": "d", "status": "dropped_irrelevant", "score": 0.1},
            {"id": "e", "status": "candidate", "score": None},
        ]
        self.assertEqual([r["id"] for r in engine_cases.unscored_live_candidates(rows)], ["b", "e"])

    def test_relevance_calls_after_counts_only_answered_ones(self):
        calls = [
            {"kind": "score_relevance", "status": 503},
            {"kind": "score_relevance", "status": 200},
            {"kind": "prepare_question", "status": 200},
            {"kind": "score_relevance", "status": None},
            {"kind": "score_relevance", "status": 200},
        ]
        self.assertEqual(len(engine_cases.relevance_calls_after(calls)), 2)


class LogTailRestartTest(unittest.TestCase):
    BANNER = "make: arrancando el worker\n"

    def setUp(self):
        fd, self.path = tempfile.mkstemp(suffix=".log")
        os.close(fd)
        self.addCleanup(lambda: os.path.exists(self.path) and os.remove(self.path))

    def _write(self, mode, lines):
        with open(self.path, mode, encoding="utf-8") as fh:
            fh.write("".join(f'time=2026-12-09T10:00:00Z level=INFO msg="{m}"\n' for m in lines))

    def _msgs(self, tail):
        return [line["msg"] for line in tail.poll()]

    def test_shrunk_log_is_read_again_from_zero(self):
        self._write("w", ["viejo 1", "viejo 2", "viejo 3"])
        tail = mat_run.LogTail(path=self.path)
        self._write("a", ["viejo 4"])
        self.assertEqual(self._msgs(tail), ["viejo 4"])
        self._write("w", ["nuevo"])  # truncated, shorter than the offset
        self.assertEqual(self._msgs(tail), ["viejo 4", "nuevo"])

    def _restart_longer(self):
        """The new log keeps make's banner and outgrows the old offset before any poll."""
        with open(self.path, "w", encoding="utf-8") as fh:
            fh.write(self.BANNER)
        self._write("a", ["Worker listo", "Mensaje fallido: se reintenta"] + [f"linea {i}" for i in range(6)])

    def test_plain_poll_misses_a_restart_that_outgrew_the_offset(self):
        with open(self.path, "w", encoding="utf-8") as fh:
            fh.write(self.BANNER)
        self._write("a", [f"viejo {i}" for i in range(5)])
        tail = mat_run.LogTail(path=self.path)
        self._restart_longer()
        # This is the M2 hole: the old offset lands past the retry line of the new start,
        # the banner did not change and the file did not shrink, so it is never seen.
        self.assertEqual(tail.truncations, 0)
        self.assertEqual(tail.find("Mensaje fallido: se reintenta"), [])
        self.assertEqual(tail.truncations, 0)

    def test_restarting_start_reads_the_old_tail_and_the_whole_new_log(self):
        with open(self.path, "w", encoding="utf-8") as fh:
            fh.write(self.BANNER)
        self._write("a", ["viejo 1"])
        tail = mat_run.LogTail(path=self.path)
        self._write("a", ["viejo 2"])  # written before the SIGKILL, never polled
        calls = []

        def fake_start(timeout=240):
            calls.append(timeout)
            self._restart_longer()
            return True

        start = engine_cases.restarting_start(tail, fake_start)
        self.assertTrue(start(timeout=7))
        self.assertEqual(calls, [7])
        self.assertEqual(len(tail.find("Mensaje fallido: se reintenta")), 1)
        msgs = [line["msg"] for line in tail.lines]
        self.assertEqual(msgs[0], "viejo 2")
        self.assertIn("Worker listo", msgs)

    def test_worker_with_double_patches_start_worker_with_the_restart_hook(self):
        with open(self.path, "w", encoding="utf-8") as fh:
            fh.write(self.BANNER)
        self._write("a", ["viejo 1"])
        res = mat_run.Result("M2", "test")
        double = mock.Mock(url="http://127.0.0.1:1")
        starts = []

        def fake_env_start(extra_env=None, timeout=180):
            starts.append(extra_env)
            if len(starts) == 1:  # the start that enters the case: a short log
                with open(self.path, "w", encoding="utf-8") as fh:
                    fh.write(self.BANNER)
                self._write("a", ["Worker listo"])
            else:  # the restart after the SIGKILL: longer than the first one
                self._restart_longer()
            return True

        with (
            mock.patch.object(mat_run.LogTail.__init__, "__defaults__", (self.path,)),
            mock.patch.object(engine_cases, "_stop_worker"),
            mock.patch.object(engine_cases, "_start_worker_env", side_effect=fake_env_start),
            mock.patch.object(mat_run, "start_worker") as restore,
        ):
            with engine_cases._worker_with_double(res, double) as tail:
                self._write("a", ["chunk procesado (fase 1)"])  # before the SIGKILL
                self.assertTrue(mat_run.start_worker(timeout=5))  # the restart inside M2
                self.assertEqual(len(tail.find("Mensaje fallido: se reintenta")), 1)
                msgs = [line["msg"] for line in tail.lines]
                self.assertEqual(msgs[0], "chunk procesado (fase 1)")
            self.assertEqual(len(starts), 2)
            self.assertEqual(starts[1]["LLM_LOCAL_BASE_URL"], double.url)
            restore.assert_called_once_with()


class _FakeTail:
    def __init__(self, retry_lines=None):
        self._retry_lines = list(retry_lines or [])

    def find(self, msg_prefix, start=0, **fields):
        if msg_prefix == "Mensaje fallido: se reintenta":
            return list(self._retry_lines)
        return []


class EngineCasesHelpersTest(unittest.TestCase):
    def test_candidate_score_rows_joins_chunk_without_bare_chunk_sequence(self):
        captured = []

        def fake_sql(query):
            captured.append(query)
            return [{"id": "c1", "status": "candidate", "score": 0.9}]

        job_id = "11111111-1111-1111-1111-111111111111"
        with mock.patch.object(mat_run, "sql", side_effect=fake_sql):
            rows = engine_cases._candidate_score_rows(job_id)

        self.assertEqual(len(rows), 1)
        self.assertEqual(len(captured), 1)
        sql_text = captured[0]
        self.assertNotIn("ORDER BY chunk_sequence", sql_text)
        self.assertNotIn("chunk_sequence", sql_text)
        self.assertIn("JOIN content.material_pipeline_chunk ch ON ch.id = c.chunk_id", sql_text)
        self.assertIn("ORDER BY ch.seq, c.id", sql_text)
        self.assertIn(job_id, sql_text)

    def test_m2_fails_and_exits_nonzero_when_kill_window_missed(self):
        for miss_reason in ("ventana_pasada", "un_solo_trozo", "timeout"):
            with self.subTest(miss_reason=miss_reason):
                with tempfile.TemporaryDirectory() as tmpdir:
                    args = types.SimpleNamespace(out_dir=tmpdir, pdf=None, timeout_min=None)

                    @contextlib.contextmanager
                    def fake_worker(res, double):
                        yield _FakeTail()

                    def fake_run_m2(res, _args, _cfg):
                        res.ids["job_id"] = "22222222-2222-2222-2222-222222222222"
                        res.check("generate-assessment responde 202", 202, 202, True)
                        res.measure("window", {"result": miss_reason, "waited_s": 1.0, "chunks_total": 1})
                        res.check("la cola del material queda vacía", 0, 0, True)

                    with (
                        mock.patch.object(engine_cases, "_worker_with_double", side_effect=fake_worker),
                        mock.patch.object(mat_run, "case_m2", side_effect=fake_run_m2),
                    ):
                        summary = engine_cases.run_case("M2", args)

                    self.assertEqual(summary["status"], "not_tested")
                    self.assertTrue(summary["failed"], "missed M2 kill window must fail at least one assertion")
                    self.assertEqual(e2e_env.exit_code([summary]), e2e_env.EXIT_FAILED)
                    with open(os.path.join(tmpdir, "M2.json"), encoding="utf-8") as fh:
                        saved = json.load(fh)
                    self.assertEqual(saved["status"], "not_tested")

    def test_m2_passes_when_kill_window_hit_and_no_retries(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            args = types.SimpleNamespace(out_dir=tmpdir, pdf=None, timeout_min=None)

            @contextlib.contextmanager
            def fake_worker(res, double):
                yield _FakeTail()

            def fake_run_m2(res, _args, _cfg):
                res.ids["job_id"] = "33333333-3333-3333-3333-333333333333"
                res.check("generate-assessment responde 202", 202, 202, True)
                res.measure("window", {"result": "acertada", "waited_s": 2.0, "chunks_total": 2})

            with (
                mock.patch.object(engine_cases, "_worker_with_double", side_effect=fake_worker),
                mock.patch.object(mat_run, "case_m2", side_effect=fake_run_m2),
            ):
                summary = engine_cases.run_case("M2", args)

            self.assertEqual(summary["status"], "passed")
            self.assertEqual(summary["failed"], [])
            self.assertEqual(e2e_env.exit_code([summary]), e2e_env.EXIT_OK)

    def test_measure_job_parses_real_reduce_and_phase_log_lines(self):
        job_id = "44444444-4444-4444-4444-444444444444"
        with tempfile.NamedTemporaryFile("w+", encoding="utf-8", delete=False) as fh:
            log_path = fh.name
        self.addCleanup(lambda: os.path.exists(log_path) and os.remove(log_path))

        tail = mat_run.LogTail(path=log_path)
        lines = [
            f'time=2026-12-09T10:00:00Z level=INFO msg="material porcionado y persistido (fase 0)" job_id={job_id} chunks=2\n',
            f'time=2026-12-09T10:00:05Z level=INFO msg="chunk procesado (fase 1)" job_id={job_id} seq=0\n',
            f'time=2026-12-09T10:00:07Z level=WARN msg="chunk aislado (fase 1)" job_id={job_id} seq=1 reason_code=digest_exhausted_quality\n',
            f'time=2026-12-09T10:00:10Z level=INFO msg="chunk procesado (fase 1)" job_id={job_id} seq=2\n',
            f'time=2026-12-09T10:00:12Z level=INFO msg="pasada 1 de dedupe completa" job_id={job_id} candidatas=6\n',
            f'time=2026-12-09T10:00:14Z level=INFO msg="pasada 2 de relevancia completa" job_id={job_id} puntuadas=6\n',
            f'time=2026-12-09T10:00:15Z level=INFO msg="pasada 3 de calidad completa" job_id={job_id} validas=6\n',
            f'time=2026-12-09T10:00:16Z level=INFO msg="pasada 4 de selección final completa" job_id={job_id} seleccionadas=6\n',
            f'time=2026-12-09T10:00:17Z level=INFO msg="fase 2 completa: draft entregado" job_id={job_id} assessment_id=a1\n',
        ]
        with open(log_path, "w", encoding="utf-8") as fh:
            fh.writelines(lines)

        res = mat_run.Result("M1", "test")
        with (
            mock.patch.object(mat_run, "chunk_rows", return_value=[]),
            mock.patch.object(mat_run, "candidate_stats", return_value={"total": 6, "by_status": {}, "by_type_and_status": {}}),
            mock.patch.object(mat_run, "job_row", return_value={"created_at": "2026-12-09T10:00:00Z", "completed_at": "2026-12-09T10:00:17Z"}),
        ):
            mat_run.measure_job(res, job_id, tail)

        self.assertEqual(
            sorted(res.data["measured"]["reduce_passes"]),
            ["pasada_1", "pasada_2", "pasada_3", "pasada_4"],
        )
        self.assertEqual(res.data["measured"]["chunks_isolated_in_log"], 1)
        timing = res.data["measured"]["timing"]
        self.assertEqual(timing["phase1_s"], 10.0)
        self.assertEqual(timing["phase2_s"], 7.0)
        self.assertEqual(timing["total_s"], 17.0)


if __name__ == "__main__":
    unittest.main()
