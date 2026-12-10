"""Tests of `scripts/e2e/material/engine_cases.py` (and the `run.py` helpers it relies on). No Docker, no network."""
import contextlib
import json
import os
import sys
import tempfile
import types
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import e2e_env  # noqa: E402
from material import engine_cases, run as mat_run  # noqa: E402
from material.ollama_double import QUESTION_TYPES  # noqa: E402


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
        self._write("a", ["Worker listo", "Mensaje enviado a la cola muerta"] + [f"linea {i}" for i in range(6)])

    def test_plain_poll_misses_a_restart_that_outgrew_the_offset(self):
        with open(self.path, "w", encoding="utf-8") as fh:
            fh.write(self.BANNER)
        self._write("a", [f"viejo {i}" for i in range(5)])
        tail = mat_run.LogTail(path=self.path)
        self._restart_longer()
        # This is the M2 hole: the old offset lands past the dead-letter line of the new start,
        # the banner did not change and the file did not shrink, so it is never seen.
        self.assertEqual(tail.truncations, 0)
        self.assertEqual(tail.find("Mensaje enviado a la cola muerta"), [])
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
        self.assertEqual(len(tail.find("Mensaje enviado a la cola muerta")), 1)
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
                self.assertEqual(len(tail.find("Mensaje enviado a la cola muerta")), 1)
                msgs = [line["msg"] for line in tail.lines]
                self.assertEqual(msgs[0], "chunk procesado (fase 1)")
            self.assertEqual(len(starts), 2)
            self.assertEqual(starts[1]["LLM_LOCAL_BASE_URL"], double.url)
            restore.assert_called_once_with()


class _FakeTail:
    def __init__(self, dead_lines=None):
        self._dead_lines = list(dead_lines or [])

    def find(self, msg_prefix, start=0, **fields):
        if msg_prefix == "Mensaje enviado a la cola muerta":
            return list(self._dead_lines)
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
