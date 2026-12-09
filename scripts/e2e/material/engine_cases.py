#!/usr/bin/env python3
"""Casos E2E M6, M8, M7, M2 y M3 sobre OllamaDouble (motor de flujo AR-WORKER.3).

Solo biblioteca estándar de Python 3. Levanta OllamaDouble en 127.0.0.1:0, reinicia
el worker local apuntando al doble con las variables de rescate rápidas y restaura el
worker por defecto al terminar cada caso.
"""
import argparse
import contextlib
import json
import os
import subprocess
import sys
import time
import traceback

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))

import e2e_env  # noqa: E402
from material import run as mat_run  # noqa: E402
from material.ollama_double import QUESTION_TYPES, OllamaDouble  # noqa: E402

CASES = {
    "M6": {
        "title": "Bucle de repetición total en un trozo (5 tipos): degraded con no_candidates_quality",
        "school": mat_run.SAN_IGNACIO,
        "pdf": "fotosintesis.pdf",
        "timeout_min": 5,
        "needs_model": False,
    },
    "M8": {
        "title": "Bucle de repetición en un tipo (multiple_select): degraded con no_multiple_select_quality",
        "school": mat_run.SAN_IGNACIO,
        "pdf": "fotosintesis.pdf",
        "timeout_min": 5,
        "needs_model": False,
    },
    "M7": {
        "title": "Caída de Ollama en score_relevance: waiting_on=service y reanudación sin repetir",
        "school": mat_run.SAN_IGNACIO,
        "pdf": "ciclo_del_agua.pdf",
        "timeout_min": 5,
        "needs_model": False,
    },
    "M2": {
        "title": "Reanudación tras SIGKILL en fase 1 contra OllamaDouble con demora",
        "school": mat_run.SAN_IGNACIO,
        "pdf": "fotosintesis.pdf",
        "timeout_min": 5,
        "window_timeout_min": 3,
        "needs_model": False,
    },
    "M3": {
        "title": "Escuela con pipeline apagado: failed fase 0 sin pasar por processing",
        "school": mat_run.GLOBAL_ENGLISH,
        "pdf": "ciclo_del_agua.pdf",
        "timeout_min": 3,
        "needs_model": False,
    },
}


def _chunk_reason_rows(job_id):
    return mat_run.sql(
        "SELECT seq, status, reason_code "
        f"FROM content.material_pipeline_chunk WHERE job_id = '{mat_run.uid(job_id)}' ORDER BY seq"
    )


def _candidate_score_rows(job_id):
    return mat_run.sql(
        "SELECT c.id, c.status, c.score "
        "FROM content.material_pipeline_candidate c "
        "JOIN content.material_pipeline_chunk ch ON ch.id = c.chunk_id "
        f"WHERE c.job_id = '{mat_run.uid(job_id)}' "
        "ORDER BY ch.seq, c.id"
    )


# Call kinds that must not reach the double once M7 brings it back up: phase 1 and the
# phase 2 steps that ran before the park are already persisted. The preparation that
# learning enqueues when the draft is delivered (prepare_question) and the review lane
# (review_answer) are traffic born inside the case, not a repetition.
FORBIDDEN_AFTER_RESUME = frozenset(
    ("digest_summary", "digest_ideas", "verify_candidate", "embed", "judge_pair")
)


def is_forbidden_after_resume(kind):
    return kind in FORBIDDEN_AFTER_RESUME or kind.startswith("propose_")


def unscored_live_candidates(rows):
    """Candidates the relevance pass still has to score: status=candidate and no score."""
    return [r for r in rows if r.get("status") == "candidate" and r.get("score") is None]


def relevance_calls_after(calls):
    """score_relevance calls the double answered (HTTP 200) in the given slice."""
    return [c for c in calls if c["kind"] == "score_relevance" and c["status"] == 200]


def _stop_worker():
    if not mat_run.worker_up():
        return
    subprocess.run(
        ["make", "-C", e2e_env.EDUBACK, "-s", "_stop-worker"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        timeout=60,
    )
    deadline = time.time() + 15
    while mat_run.worker_up() and time.time() < deadline:
        time.sleep(0.5)
    if mat_run.worker_up():
        mat_run.kill_worker()


def _start_worker_env(extra_env=None, timeout=180):
    if mat_run.worker_up():
        _stop_worker()
    env = {
        k: v
        for k, v in os.environ.items()
        if k not in ("EDUGO_BASE_PASSWORD", "RABBIT_PASS")
    }
    if extra_env:
        env.update(extra_env)
    out = subprocess.run(
        ["make", "-C", e2e_env.EDUBACK, "-s", "_start-worker-local"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        timeout=120,
        env=env,
    )
    if out.returncode != 0:
        raise mat_run.ApiError(f"make _start-worker-local rc={out.returncode}")
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with open(mat_run.WORKER_LOG, encoding="utf-8", errors="replace") as fh:
                if "Worker listo" in fh.read():
                    return True
        except OSError:
            pass
        time.sleep(1.5)
    return False


def restarting_start(tail, start_fn):
    """Wraps a worker start so `tail` keeps seeing the whole log across a restart.

    Starting the worker truncates the log, and the first line is make's fixed banner, so
    by the time `tail` polls again the new log may already be longer than the old offset
    and nothing tells it the file was replaced: it would skip the new start. The wrapper
    reads what the old log still holds, starts the worker and rereads from offset 0.
    """

    def start(timeout=240):
        tail.poll()
        try:
            return start_fn(timeout=timeout)
        finally:
            tail.restarted()

    return start


@contextlib.contextmanager
def _worker_with_double(res, double):
    double.start()
    res.measure("double_url", double.url)
    extra_env = {
        "LLM_LOCAL_BASE_URL": double.url,
        "AI_RESCUE_ENABLED": "true",
        "AI_RESCUE_SWEEP_INTERVAL": "3s",
        "AI_RESCUE_RETRY_BACKOFF": "3s,3s,3s,3s,3s",
    }
    _stop_worker()
    ready = _start_worker_env(extra_env=extra_env)
    if not ready:
        raise mat_run.ApiError("el worker con OllamaDouble no reportó «Worker listo»")
    tail = mat_run.LogTail()
    orig_start_worker = mat_run.start_worker
    mat_run.start_worker = restarting_start(
        tail, lambda timeout=240: _start_worker_env(extra_env=extra_env, timeout=timeout)
    )
    try:
        yield tail
    finally:
        mat_run.start_worker = orig_start_worker
        double.stop()
        _stop_worker()
        mat_run.start_worker()


def _check_no_retry_log_and_dlq(res, tail, dlq_base):
    retry_lines = tail.find("Mensaje fallido: se reintenta")
    res.check(
        "cero líneas «Mensaje fallido: se reintenta» en el log del worker",
        0,
        len(retry_lines),
        not retry_lines,
    )
    ok, work = mat_run.wait_queue(mat_run.Q_MATERIAL, lambda d: d["total"] == 0, 60)
    res.check("la cola del material queda vacía", 0, work["total"], ok, work)
    dead = mat_run.queue_depth(mat_run.Q_MATERIAL + ".dlq")["total"]
    res.check("la cola muerta del material no crece", dlq_base, dead, dead == dlq_base)


def _run_loop_case(res, args, cfg, loop_types, expected_reason, expected_propose_c0, expected_verify_c0):
    school = cfg["school"]
    pdf_path = mat_run.resolve_pdf(args.pdf or cfg["pdf"])
    token = mat_run.teacher_token(school)
    double = OllamaDouble()
    double.set_loop_chunk(0, types=loop_types)

    dlq_base = mat_run.queue_depth(mat_run.Q_MATERIAL + ".dlq")["total"]
    res.measure("queues_before", mat_run.depths())
    material_id = mat_run.upload_material(res, token, school, pdf_path, res.data["case"])

    with _worker_with_double(res, double) as tail:
        status, body = mat_run.request_generation(token, material_id)
        res.check("generate-assessment responde 202", 202, status, status == 202, {"body": body})
        job_id = body["id"]
        res.ids["job_id"] = job_id

        timeout = (args.timeout_min or cfg["timeout_min"]) * 60
        job, reason, marks = mat_run.follow_job(res, job_id, tail, timeout, dlq_base)
        mat_run.measure_job(res, job_id, tail)
        snap = double.snapshot()
        res.measure("double_snapshot", {"call_counts": snap["call_counts"], "total_calls": snap["total_calls"]})

        chunk0_propose = [
            c for c in snap["calls"] if c["chunk_idx"] == 0 and c["kind"].startswith("propose_")
        ]
        chunk0_verify = [
            c for c in snap["calls"] if c["chunk_idx"] == 0 and c["kind"] == "verify_candidate"
        ]
        res.check(
            "llamadas propose_* en el trozo del bucle",
            expected_propose_c0,
            len(chunk0_propose),
            len(chunk0_propose) == expected_propose_c0,
        )
        res.check(
            "llamadas verify_candidate en el trozo del bucle",
            expected_verify_c0,
            len(chunk0_verify),
            len(chunk0_verify) == expected_verify_c0,
        )
        mat_run.check_done_only_at_phase2(res, marks)
        res.check(
            "el job termina en done con phase=2",
            "done / 2",
            f"{job['status']} / {job['phase']}",
            job["status"] == "done" and job["phase"] == 2,
            {"reason": reason, "last_error": job["last_error"]},
        )
        res.check(
            "outcome del job es degraded",
            "degraded",
            job.get("outcome"),
            job.get("outcome") == "degraded",
        )
        res.check(
            "reason_code del job es None (Menor 14)",
            None,
            job.get("reason_code"),
            job.get("reason_code") is None,
        )
        _, view = mat_run.call(
            "GET",
            f"{mat_run.LEARNING}/api/v1/materials/{material_id}/assessment-job",
            None,
            token,
            ok=None,
        )
        view = mat_run.unwrap(view) if isinstance(view, dict) else {}
        res.check(
            "assessment-job reporta outcome=degraded, chunks_degraded=1 y reason_code=None",
            ("degraded", 1, None),
            (view.get("outcome"), view.get("chunks_degraded"), view.get("reason_code")),
            view.get("outcome") == "degraded"
            and view.get("chunks_degraded") == 1
            and view.get("reason_code") is None,
            view,
        )
        chunk_reasons = _chunk_reason_rows(job_id)
        degraded_chunks = [c for c in chunk_reasons if c["status"] == "done" and c["reason_code"]]
        res.check(
            "exactamente 1 trozo degradado con su reason_code",
            [expected_reason],
            [c["reason_code"] for c in degraded_chunks],
            len(degraded_chunks) == 1 and degraded_chunks[0]["reason_code"] == expected_reason,
            chunk_reasons,
        )
        _check_no_retry_log_and_dlq(res, tail, dlq_base)


def case_m6(res, args, cfg):
    _run_loop_case(
        res, args, cfg,
        loop_types=None,
        expected_reason="no_candidates_quality",
        expected_propose_c0=10,
        expected_verify_c0=0,
    )


def case_m8(res, args, cfg):
    _run_loop_case(
        res, args, cfg,
        loop_types=["multiple_select"],
        expected_reason="no_multiple_select_quality",
        expected_propose_c0=6,
        expected_verify_c0=4,
    )


def case_m7(res, args, cfg):
    school = cfg["school"]
    pdf_path = mat_run.resolve_pdf(args.pdf or cfg["pdf"])
    token = mat_run.teacher_token(school)
    drop_k = 2
    double = OllamaDouble()
    double.set_drop_on_relevance(drop_k)

    dlq_base = mat_run.queue_depth(mat_run.Q_MATERIAL + ".dlq")["total"]
    res.measure("queues_before", mat_run.depths())
    material_id = mat_run.upload_material(res, token, school, pdf_path, "M7")

    with _worker_with_double(res, double) as tail:
        status, body = mat_run.request_generation(token, material_id)
        res.check("generate-assessment responde 202", 202, status, status == 202, {"body": body})
        job_id = body["id"]
        res.ids["job_id"] = job_id

        timeout = (args.timeout_min or cfg["timeout_min"]) * 60
        deadline = time.time() + timeout
        parked_job = None
        while time.time() < deadline:
            row = mat_run.job_row(job_id)
            if row and row.get("waiting_on") == "service":
                parked_job = row
                break
            if row and row["status"] in ("done", "failed"):
                parked_job = row
                break
            tail.poll()
            time.sleep(1.0)

        res.check(
            "el job aparca en waiting_on=service con reason_code=score_relevance_service",
            ("processing", "service", "score_relevance_service"),
            (
                parked_job["status"],
                parked_job.get("waiting_on"),
                parked_job.get("reason_code"),
            )
            if parked_job
            else None,
            parked_job is not None
            and parked_job["status"] == "processing"
            and parked_job.get("waiting_on") == "service"
            and parked_job.get("reason_code") == "score_relevance_service",
        )
        ok_q, work = mat_run.wait_queue(mat_run.Q_MATERIAL, lambda d: d["total"] == 0, 30)
        res.check("cola vacía al aparcar", 0, work["total"], ok_q, work)
        dead_at_park = mat_run.queue_depth(mat_run.Q_MATERIAL + ".dlq")["total"]
        res.check("cola muerta sin cambios al aparcar", dlq_base, dead_at_park, dead_at_park == dlq_base)

        cands_at_park = _candidate_score_rows(job_id)
        scored_at_park = [c for c in cands_at_park if c["score"] is not None]
        res.check(
            f"{drop_k - 1} score(s) ya persistidos en DB antes de aparcar",
            drop_k - 1,
            len(scored_at_park),
            len(scored_at_park) == drop_k - 1,
            cands_at_park,
        )
        # Read while the double is still down, so nothing can score in between.
        pending_at_park = unscored_live_candidates(cands_at_park)
        res.measure("unscored_live_at_park", len(pending_at_park))

        snap_park = double.snapshot()
        calls_before_up = snap_park["total_calls"]
        res.measure("snapshot_at_park", snap_park["call_counts"])
        judge_before_park = snap_park["call_counts"].get("judge_pair", 0)
        res.check(
            "al menos 1 llamada a judge_pair antes de aparcar (zona gris ejercitada)",
            "≥1",
            judge_before_park,
            judge_before_park >= 1,
            snap_park["call_counts"],
        )

        double.bring_up()
        job, reason, marks = mat_run.follow_job(res, job_id, tail, timeout, dlq_base)
        mat_run.measure_job(res, job_id, tail)
        snap_after = double.snapshot()
        after_calls = snap_after["calls"][calls_before_up:]
        res.measure("calls_after_bring_up", [c["kind"] for c in after_calls])

        must_forbid = ["digest_summary", "digest_ideas", "verify_candidate", "embed", "judge_pair"]
        must_forbid += [f"propose_{qt}" for qt in QUESTION_TYPES]
        must_allow = ["prepare_question", "review_answer", "score_relevance"]
        res.check(
            "la lista de prohibidas cubre digest/propose/verify/embed/judge y deja fuera "
            "prepare_question, review_answer y score_relevance",
            {"prohibidas": must_forbid, "permitidas": must_allow},
            {
                "prohibidas": [k for k in must_forbid if is_forbidden_after_resume(k)],
                "permitidas": [k for k in must_allow if not is_forbidden_after_resume(k)],
            },
            all(is_forbidden_after_resume(k) for k in must_forbid)
            and not any(is_forbidden_after_resume(k) for k in must_allow),
        )
        forbidden = [c["kind"] for c in after_calls if is_forbidden_after_resume(c["kind"])]
        res.check(
            "0 llamadas a digest/propose/verify/embed/judge tras bring_up()",
            [],
            forbidden,
            not forbidden,
        )
        # Relevance has to go on after the resume, not just "nothing forbidden happened".
        # score_relevance has attempts=2 in internal/policy/default.json, but the second
        # attempt only follows a failed first one, and once brought up the double answers
        # every score_relevance with a valid 200 ("central"). So the resumed pass makes
        # exactly one call per live candidate left unscored at the park (the one whose call
        # was dropped included); already scored ones are skipped (RelevancePass.Run). Only
        # 200s are counted: a sweep that resumed against the downed double before
        # bring_up() would have left 503s, which belong to the park, not the resume.
        relevance_after = relevance_calls_after(after_calls)
        res.check(
            "tras bring_up(), score_relevance = candidatas vivas sin puntuar al aparcar",
            len(pending_at_park),
            len(relevance_after),
            len(relevance_after) == len(pending_at_park) and len(pending_at_park) > 0,
            {"pending_at_park": pending_at_park},
        )
        res.check(
            "el job termina en done con phase=2 tras reanudar",
            "done / 2",
            f"{job['status']} / {job['phase']}",
            job["status"] == "done" and job["phase"] == 2,
            {"reason": reason, "waiting_on": job.get("waiting_on"), "reason_code": job.get("reason_code")},
        )
        res.check(
            "waiting_on y reason_code quedan limpios al entregar",
            (None, None),
            (job.get("waiting_on"), job.get("reason_code")),
            job.get("waiting_on") is None and job.get("reason_code") is None,
        )
        res.check(
            "resume_count >= 1 tras reanudar por barrido",
            "≥1",
            job.get("resume_count"),
            (job.get("resume_count") or 0) >= 1,
        )
        _check_no_retry_log_and_dlq(res, tail, dlq_base)


def case_m2(res, args, cfg):
    double = OllamaDouble()
    double.set_delay(0.5)
    with _worker_with_double(res, double) as tail:
        mat_run.case_m2(res, args, cfg)
        window = res.data["measured"].get("window") or {}
        window_hit = window.get("result") == "acertada"
        if not window_hit:
            res.data["status"] = "not_tested"
        res.check(
            "M2: ventana de fase 1 acertada (SIGKILL ejecutado)",
            "acertada",
            window.get("result"),
            window_hit,
            window,
        )
        retry_lines = tail.find("Mensaje fallido: se reintenta")
        res.check(
            "M2: cero líneas «Mensaje fallido: se reintenta»",
            0,
            len(retry_lines),
            not retry_lines,
        )


def case_m3(res, args, cfg):
    double = OllamaDouble()
    with _worker_with_double(res, double) as tail:
        mat_run.case_m3(res, args, cfg)
        retry_lines = tail.find("Mensaje fallido: se reintenta")
        res.check(
            "M3: cero líneas «Mensaje fallido: se reintenta»",
            0,
            len(retry_lines),
            not retry_lines,
        )


RUNNERS = {
    "M6": case_m6,
    "M8": case_m8,
    "M7": case_m7,
    "M2": case_m2,
    "M3": case_m3,
}


def run_case(name, args):
    cfg = CASES[name]
    res = mat_run.Result(name, cfg["title"])
    print(f"\n== {name} · {cfg['title']}", flush=True)
    try:
        RUNNERS[name](res, args, cfg)
    except Exception as err:
        res.data["error"] = f"{type(err).__name__}: {err}"
        res.measure("traceback", traceback.format_exc()[-1500:])
        print("  ERROR:", res.data["error"], flush=True)
    finally:
        res.data["finished_at"] = mat_run.now_iso()
        res.data["needs_model"] = cfg["needs_model"]
        status = res.data.get("status") or ("passed" if res.passed() else "failed")
        res.data["status"] = status
        os.makedirs(args.out_dir, exist_ok=True)
        path = os.path.join(args.out_dir, f"{name}.json")
        with open(path, "w", encoding="utf-8") as fh:
            json.dump(res.data, fh, indent=2, ensure_ascii=False, default=str)
            fh.write("\n")
        failed = [a["name"] for a in res.data["asserted"] if not a["pass"]]
        status_label = "NO PROBADO" if status == "not_tested" else ("PASA" if res.passed() else "NO PASA")
        print(
            f"== {name}: {status_label} · "
            f"{len(res.data['asserted'])} afirmaciones, {len(failed)} en rojo · {path}",
            flush=True,
        )
    return {
        "case": name,
        "needs_model": cfg["needs_model"],
        "status": status,
        "error": res.data["error"],
        "seeded": bool(res.data["ids"]),
        "asserted": len(res.data["asserted"]),
        "failed": failed,
    }


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Casos M6, M8, M7, M2 y M3 del motor de flujo sobre OllamaDouble."
    )
    parser.add_argument("--cases", help="lista separada por comas, p. ej. M6,M7,M8")
    parser.add_argument("--list", action="store_true", help="lista los casos y sale")
    parser.add_argument("--pdf", help="otro PDF para M6/M8/M7/M2/M3")
    parser.add_argument("--timeout-min", type=int, help="tope de espera en minutos")
    parser.add_argument("--out-dir", help="carpeta de salida (obligatoria para correr)")
    parser.add_argument("--no-model", action="store_true", help="corre todos los casos sin modelo")
    args = parser.parse_args(argv)

    if args.list:
        for name, cfg in CASES.items():
            mark = "modelo" if cfg["needs_model"] else "sin modelo"
            print(f"{name}  {mark:10}  tope {cfg['timeout_min']:>2} min  {cfg['title']}")
        return e2e_env.EXIT_OK

    if bool(args.cases) == args.no_model:
        print("hay que dar --cases o --no-model, uno de los dos (o --list)", file=sys.stderr)
        return e2e_env.EXIT_USAGE

    if args.no_model:
        names = [n for n, cfg in CASES.items() if not cfg["needs_model"]]
    else:
        names = [n.strip().upper() for n in args.cases.split(",") if n.strip()]

    unknown = [n for n in names if n not in CASES]
    if unknown:
        print(f"casos desconocidos: {unknown}; los que hay: {list(CASES)}", file=sys.stderr)
        return e2e_env.EXIT_USAGE

    try:
        e2e_env.check_out_dir(args.out_dir)
        e2e_env.enforce_guard()
        e2e_env.require_external_paths()
        args.out_dir = e2e_env.new_run_dir(args.out_dir)
    except e2e_env.UsageError as err:
        print(f"uso: {err}", file=sys.stderr)
        return e2e_env.EXIT_USAGE
    except e2e_env.GuardError as err:
        print(f"guarda: {err}", file=sys.stderr)
        return e2e_env.EXIT_GUARD
    except e2e_env.MissingPathError as err:
        print(f"entorno: {err}", file=sys.stderr)
        return e2e_env.EXIT_FAILED

    print(f"carpeta de la corrida: {args.out_dir}", flush=True)
    summaries = [run_case(name, args) for name in names]
    print(e2e_env.unmet_line(summaries), flush=True)
    return e2e_env.exit_code(summaries)


if __name__ == "__main__":
    sys.exit(main())
