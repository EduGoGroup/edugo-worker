#!/usr/bin/env python3
"""Pause-on-Ollama-down and RabbitMQ resubscribe cases (AR-MINT.4 / CA-MINT.8).

Runs against the LOCAL environment (`make -C EduBack up-local`), enforced by `e2e_env.py`:
- `PZ1,PZ2` (must run together): puts a loopback proxy in front of the worker's Ollama
  (`EDUGO_PAUSE_UPSTREAM`, default `EDUGO_OLLAMA_URL`), closes its port while seeding two
  local-mode review attempts and a short PDF, verifies that no step is exhausted and nothing is dead-lettered over
  90 s (`PZ1`, no model), then reopens the proxy and waits for completion (`PZ2`, model).
- `PZ3` (`--no-model`): closes the RabbitMQ connection serving `edugo-worker-material` via
  the management API, asserts resubscription in < 60 s and zero dead-letter changes.

Standard library only. Usage, from the worker root:

    python3 scripts/e2e/pause/run.py --list
    EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/pause/run.py --no-model --out-dir <carpeta>
    EDUGO_BASE_PASSWORD=<clave> python3 scripts/e2e/pause/run.py --cases PZ1,PZ2 --out-dir <carpeta>
"""
import argparse
import http.client
import http.server
import importlib.util
import json
import os
import socket
import subprocess
import sys
import threading
import time
import traceback
import urllib.error
import urllib.parse

HERE = os.path.dirname(os.path.abspath(__file__))
E2E = os.path.dirname(HERE)
if E2E not in sys.path:
    sys.path.insert(0, E2E)
REVISION_DIR = os.path.join(E2E, "revision")
if REVISION_DIR not in sys.path:
    sys.path.insert(0, REVISION_DIR)

import common as c  # noqa: E402 - needs the paths above
import e2e_env  # noqa: E402
import flow as f  # noqa: E402
from cases_data import ACTORS, CASES as REVISION_CASES  # noqa: E402


def _load_material():
    """material/run.py under its own module name: `run` would clash with revision's."""
    spec = importlib.util.spec_from_file_location("material_run",
                                                  os.path.join(E2E, "material", "run.py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)  # its main() is behind `if __name__ == "__main__"`
    return module


m = _load_material()

CASES = {
    "PZ1": {"title": "Puerta cerrada ante Ollama caído: cero reintentos y cero cola muerta en 90 s",
            "needs_model": False, "reviews": 2, "pdf": "ciclo_del_agua.pdf",
            "actors": "science_5b", "exam": "R3", "pause_seconds": 90},
    "PZ2": {"title": "Puerta reabierta al volver Ollama: reanuda y completa sin cola muerta",
            "needs_model": True, "timeout_min": 20},
    "PZ3": {"title": "Conexión de carril cerrada por broker: re-suscribe en < 60 s sin cola muerta",
            "needs_model": False, "consumer_tag": "edugo-worker-material",
            "queue": c.MATERIAL_QUEUE, "timeout_s": 60},
}
ORDER = ["PZ1", "PZ2", "PZ3"]

PAUSED_MSG = "inferencia local pausada: Ollama no responde"
RESUMED_MSG = "inferencia local reanudada: Ollama responde"
SUB_LOST_MSG = "suscripción de carril perdida; se volverá a suscribir"
SUB_RESTORED_MSG = "suscripción de carril restablecida"
# The queue is only transport (AR-WORKER.4): there is no retry line. While the gate is
# closed no step runs, so the engine (internal/flow) must not exhaust any.
STEP_EXHAUSTED_MSG = "paso agotado"
DEAD_LETTER_MSG = "Mensaje enviado a la cola muerta"

HOP_BY_HOP_HEADERS = frozenset({
    "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
    "te", "trailers", "transfer-encoding", "upgrade", "content-length",
})


# ---------------------------------------------------------------- loopback HTTP proxy

def _read_chunked(rfile):
    chunks = []
    while True:
        size_line = rfile.readline()
        if not size_line:
            break
        size_hex = size_line.split(b";", 1)[0].strip()
        if not size_hex:
            continue
        size = int(size_hex, 16)
        if size == 0:
            while rfile.readline() not in (b"\r\n", b"\n", b""):
                pass
            break
        chunks.append(rfile.read(size))
        rfile.readline()
    return b"".join(chunks)


class _ProxyServer(http.server.ThreadingHTTPServer):
    allow_reuse_address = True
    daemon_threads = True


def _make_handler(upstream_parts):
    base_path = upstream_parts.path.rstrip("/")
    use_https = upstream_parts.scheme == "https"
    netloc = upstream_parts.netloc

    class _ProxyHandler(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def _forward(self):
            transfer = self.headers.get("Transfer-Encoding", "").lower()
            if "chunked" in transfer:
                body = _read_chunked(self.rfile)
            elif "Content-Length" in self.headers:
                length = int(self.headers["Content-Length"])
                body = self.rfile.read(length) if length > 0 else b""
            else:
                body = None

            headers = {k: v for k, v in self.headers.items()
                       if k.lower() not in HOP_BY_HOP_HEADERS and k.lower() != "host"}
            if body is not None:
                headers["Content-Length"] = str(len(body))

            path = self.path if self.path.startswith("/") else "/" + self.path
            target = f"{base_path}{path}" if base_path else path
            conn_cls = http.client.HTTPSConnection if use_https else http.client.HTTPConnection
            conn = conn_cls(netloc, timeout=300)
            try:
                conn.request(self.command, target, body=body, headers=headers)
                resp = conn.getresponse()
                resp_body = b"" if self.command == "HEAD" else resp.read()
                self.send_response(resp.status, resp.reason)
                for key, value in resp.getheaders():
                    if key.lower() not in HOP_BY_HOP_HEADERS:
                        self.send_header(key, value)
                self.send_header("Content-Length", str(len(resp_body)))
                self.end_headers()
                if resp_body:
                    self.wfile.write(resp_body)
            except (OSError, http.client.HTTPException) as err:
                msg = f"upstream proxy error: {err}".encode()
                try:
                    self.send_response(502, "Bad Gateway")
                    self.send_header("Content-Type", "text/plain; charset=utf-8")
                    self.send_header("Content-Length", str(len(msg)))
                    self.end_headers()
                    if self.command != "HEAD":
                        self.wfile.write(msg)
                except OSError:
                    pass
            finally:
                conn.close()

        def do_GET(self):  # noqa: N802
            self._forward()

        def do_POST(self):  # noqa: N802
            self._forward()

        def do_PUT(self):  # noqa: N802
            self._forward()

        def do_DELETE(self):  # noqa: N802
            self._forward()

        def do_HEAD(self):  # noqa: N802
            self._forward()

        def do_OPTIONS(self):  # noqa: N802
            self._forward()

        def do_PATCH(self):  # noqa: N802
            self._forward()

        def log_message(self, format, *args):  # noqa: A002
            pass

    return _ProxyHandler


class LoopbackProxy:
    """Reversible HTTP proxy bound strictly on a loopback address."""

    def __init__(self, upstream_url, host="127.0.0.1", port=0):
        if host not in e2e_env.LOOPBACK_HOSTS:
            raise ValueError(
                f"proxy host {host!r} is not loopback (allowed: {', '.join(e2e_env.LOOPBACK_HOSTS)})"
            )
        parsed = urllib.parse.urlsplit(upstream_url)
        if parsed.scheme not in ("http", "https") or not parsed.netloc:
            raise ValueError(f"invalid upstream_url: {upstream_url!r}")
        self._upstream = parsed
        self._host = host
        self._port = int(port)
        self._server = None
        self._thread = None
        self._lock = threading.Lock()

    @property
    def port(self):
        return self._port

    @property
    def url(self):
        host = f"[{self._host}]" if ":" in self._host else self._host
        return f"http://{host}:{self._port}"

    def open(self):
        with self._lock:
            if self._server is not None:
                return
            server_cls = type(
                "_LoopbackProxyServer",
                (_ProxyServer,),
                {"address_family": socket.AF_INET6 if ":" in self._host else socket.AF_INET},
            )
            handler_cls = _make_handler(self._upstream)
            server = server_cls((self._host, self._port), handler_cls)
            self._port = server.server_port
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            self._server = server
            self._thread = thread

    def close(self):
        with self._lock:
            server, self._server = self._server, None
            thread, self._thread = self._thread, None
        if server is not None:
            server.shutdown()
            server.server_close()
        if thread is not None:
            thread.join(timeout=5)

    def __enter__(self):
        self.open()
        return self

    def __exit__(self, exc_type, exc, tb):
        self.close()
        return False


# ---------------------------------------------------------------- shared helpers

def dead_letter_depths():
    return {c.dlq(queue): c.queue_depth(c.dlq(queue))["total"] for queue in c.WORK_QUEUES}


def start_worker_with_env(tail=None, extra_env=None):
    """Starts the local worker via Makefile, optionally overriding env vars for that spawn."""
    if c.worker_alive():
        return
    if tail is not None:
        tail.drain()
    env = {k: v for k, v in os.environ.items() if k not in ("EDUGO_BASE_PASSWORD", "RABBIT_PASS")}
    if extra_env:
        env.update(extra_env)
    proc = subprocess.run(
        ["make", "-C", c.EDUBACK, "-s", "_start-worker-local"],
        stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=300, env=env,
    )
    if proc.returncode != 0:
        out = (proc.stdout + proc.stderr).strip()[-400:]
        raise c.EnvError(f"make _start-worker-local rc={proc.returncode}: {out}")
    if tail is not None:
        tail.reset()
    c.poll(lambda: c.worker_alive() and c._log_has_ready(), 240, 2.0, "worker ready line")


def seed_reviews(case, cfg):
    """Two exams with pinned preparation and one saved (not submitted) attempt each."""
    actors = ACTORS[cfg["actors"]]
    base = REVISION_CASES[cfg["exam"]]
    seeded = []
    for index in range(1, cfg["reviews"] + 1):
        exam_cfg = dict(base, title=f"Pausa {index} de {cfg['reviews']}", prep_mode="offline")
        exam = f.prepare_exam(case, actors, exam_cfg)
        attempt_id = f.start_attempt(case, actors, exam)
        seeded.append({"assessment_id": exam["assessment_id"], "attempt_id": attempt_id,
                       "answers": len(exam["questions"])})
    case.ids["reviews"] = seeded
    return actors, seeded


def upload_short_pdf(case, pdf_name):
    """Uploads the short PDF while the worker is stopped; generation is requested after pause."""
    school = m.SAN_IGNACIO
    token = m.teacher_token(school)
    pdf = m.resolve_pdf(pdf_name)
    res = m.Result("PZ1", "PDF")
    material_id = m.upload_material(res, token, school, pdf, "PZ1")
    case.ids["material_id"] = material_id
    return token, material_id


def request_pdf_generation(case, token, material_id):
    status, body = m.request_generation(token, material_id)
    job_id = (body or {}).get("id") if isinstance(body, dict) else None
    if status != 202 or not job_id:
        raise c.ApiError(f"generate-assessment del PDF -> {status}: {body}")
    job = {"material_id": material_id, "job_id": job_id}
    case.ids["job"] = job
    return job


def settled(reviews, jobs):
    for review in reviews:
        attempt = f.attempt_row(review["attempt_id"])
        pending = [r for r in f.answer_rows(review["attempt_id"])
                   if r["question_type"] in f.REVIEWABLE and r["review_status"] == "pending"]
        if attempt["status"] != "completed" and (pending or attempt["ai_review_claimed_at"]):
            return False
    for job in jobs:
        row = m.job_row(job["job_id"])
        if not (row["status"] == "failed" or (row["status"] == "done" and row["phase"] == 2)):
            return False
    return True


def _write_case_json(case, run_dir):
    os.makedirs(run_dir, exist_ok=True)
    path = os.path.join(run_dir, case.name + ".json")
    with open(path, "w", encoding="utf-8") as fh:
        json.dump(case.as_dict(), fh, indent=2, ensure_ascii=False, default=str)


def _summary_of(case):
    failed = [a["name"] for a in case.asserted if not a["pass"]]
    return {"case": case.name, "needs_model": case.needs_model, "error": case.error,
            "seeded": bool(case.ids), "asserted": len(case.asserted), "failed": failed}


# ---------------------------------------------------------------- PZ1 + PZ2

def run_pz1_pz2(run_dir, timeout_min=None):
    """Runs PZ1 and PZ2 together on one proxy lifecycle, writing PZ1.json and PZ2.json."""
    cfg1 = CASES["PZ1"]
    cfg2 = CASES["PZ2"]
    case1 = c.Case("PZ1", cfg1["title"], needs_model=False)
    case2 = c.Case("PZ2", cfg2["title"], needs_model=True)
    upstream = os.environ.get("EDUGO_PAUSE_UPSTREAM") or e2e_env.OLLAMA
    proxy = LoopbackProxy(upstream)
    reviews, job = [], None

    try:
        case1.measured["queues_at_start"] = c.depths()
        dead_before = dead_letter_depths()
        case1.measure("dead_letters_before", dead_before)

        actors = ACTORS[cfg1["actors"]]
        review_mode = c.school_settings(actors["school"]).get("llm.review.mode")
        case1.check("precondición: la escuela usa llm.review.mode=local", "local", review_mode)

        actors, reviews = seed_reviews(case1, cfg1)
        token, material_id = upload_short_pdf(case1, cfg1["pdf"])

        # Allocate an ephemeral loopback port once, then close it before starting the worker.
        proxy.open()
        proxy.close()
        case1.measure("proxy_url", proxy.url)
        case1.measure("upstream_url", upstream)

        start_worker_with_env(
            case1.tail,
            extra_env={"LLM_LOCAL_BASE_URL": proxy.url},
        )
        paused = case1.tail.wait_for((PAUSED_MSG,), 60)
        case1.check(f"el log dice «{PAUSED_MSG}» con el proxy cerrado", True, bool(paused),
                    evidence=paused[-1] if paused else None)

        for review in reviews:
            f.submit_attempt(case1, actors, review["attempt_id"])
        job = request_pdf_generation(case1, token, material_id)
        case1.measure("queued_after_submit", c.depths())

        time.sleep(cfg1["pause_seconds"])

        lines = case1.tail.drain()
        exhausted = [ln for ln in lines if STEP_EXHAUSTED_MSG in ln]
        dead_lines = [ln for ln in lines if DEAD_LETTER_MSG in ln]
        case1.check(f"cero líneas «{STEP_EXHAUSTED_MSG}» durante {cfg1['pause_seconds']} s",
                    0, len(exhausted), evidence=exhausted[:5])
        case1.check(f"cero líneas «{DEAD_LETTER_MSG}» durante {cfg1['pause_seconds']} s",
                    0, len(dead_lines), evidence=dead_lines[:5])
        case1.check("las tres colas muertas quedan como estaban",
                    dead_before, dead_letter_depths())

        depths_paused = {q: c.queue_depth(q) for q in c.WORK_QUEUES}
        case1.measure("queue_depths_during_pause", depths_paused)
        case1.measure("unacked_messages", {q: d["unacked"] for q, d in depths_paused.items()})
    except Exception as err:  # noqa: BLE001
        case1.error = f"{type(err).__name__}: {err}"
        case1.note(traceback.format_exc(limit=4))

    try:
        case2.measured["queues_at_start"] = c.depths()
        case2.ids = dict(case1.ids)
        if case1.error is not None or not reviews or job is None:
            raise c.EnvError(f"PZ1 did not complete seeding/pause: {case1.error}")

        dead_before_pz2 = case1.measured["dead_letters_before"]
        case2.measure("dead_letters_before", dead_before_pz2)
        case2.tail = c.LogTail()

        t_open = time.time()
        proxy.open()
        resumed = case2.tail.wait_for((RESUMED_MSG,), 60)
        resume_seconds = round(time.time() - t_open, 1)
        case2.measure("time_to_resume_s", resume_seconds)
        case2.measure("resumed_log_seen", bool(resumed))
        case2.check(f"el log dice «{RESUMED_MSG}» tras abrir el proxy", True, bool(resumed),
                    evidence=resumed[-1] if resumed else None)

        timeout = (timeout_min or cfg2["timeout_min"]) * 60
        done = c.poll_soft(lambda: settled(reviews, [job]), timeout, 5)
        wall = round(time.time() - t_open, 1)
        if not done:
            case2.note(f"no todo quedó resuelto dentro del tope de {timeout // 60} min")
        for queue in c.WORK_QUEUES:
            c.wait_queue_empty(queue, 60)

        case2.check("las tres colas muertas quedan como estaban",
                    dead_before_pz2, dead_letter_depths())

        case2.measure("wall_after_reopen_s", wall)
        case2.measure("all_settled", bool(done))
        case2.measure("answers", {r["attempt_id"]: [
            {"answer_id": row["answer_id"], "review_status": row["review_status"],
             "points_awarded": row["points_awarded"]} for row in f.answer_rows(r["attempt_id"])]
            for r in reviews})
        case2.measure("attempts", {r["attempt_id"]: f.attempt_row(r["attempt_id"])["status"]
                                   for r in reviews})
        case2.measure("job", {k: m.job_row(job["job_id"])[k]
                              for k in ("status", "phase", "last_error")})
    except Exception as err:  # noqa: BLE001
        case2.error = f"{type(err).__name__}: {err}"
        case2.note(traceback.format_exc(limit=4))
    finally:
        # Always tear down the proxy and restore the worker without proxy env vars.
        try:
            c.stop_worker(case2.tail)
        except Exception as err:  # noqa: BLE001
            case2.note(f"detener worker con proxy falló: {err}")
        try:
            proxy.close()
        except Exception as err:  # noqa: BLE001
            case2.note(f"cerrar proxy falló: {err}")
        try:
            c.start_worker(case2.tail)
        except Exception as err:  # noqa: BLE001
            case2.note(f"restaurar worker limpio falló: {err}")
        try:
            case2.measure("queues_at_end", c.depths())
        except Exception as err:  # noqa: BLE001
            case2.note(f"no se pudieron leer las colas al terminar: {err}")
        _write_case_json(case1, run_dir)
        _write_case_json(case2, run_dir)

    return [_summary_of(case1), _summary_of(case2)]


# ---------------------------------------------------------------- PZ3

def _material_consumers(tag, queue):
    _, rows = c._rabbit("GET", "/consumers")
    matches = []
    for row in rows or []:
        qinfo = row.get("queue") or {}
        if row.get("consumer_tag") == tag and qinfo.get("name") == queue:
            conn = (row.get("channel_details") or {}).get("connection_name")
            matches.append({"consumer_tag": row.get("consumer_tag"),
                            "queue": qinfo.get("name"),
                            "connection_name": conn})
    return matches


def case_pz3(case):
    cfg = CASES["PZ3"]
    dead_before = dead_letter_depths()
    case.measure("dead_letters_before", dead_before)

    c.start_worker(case.tail)
    consumers_before = c.poll_soft(
        lambda: _material_consumers(cfg["consumer_tag"], cfg["queue"]), 20, 1.0,
    ) or []
    case.check("hay un consumidor edugo-worker-material activo antes de cortar",
               1, len(consumers_before), evidence=consumers_before)
    if not consumers_before:
        raise c.EnvError("no active edugo-worker-material consumer found in /api/consumers")

    old_conn = consumers_before[0].get("connection_name")
    case.check("el consumidor tiene connection_name", True, bool(old_conn),
               evidence=consumers_before[0])
    case.ids["connection_name"] = old_conn
    case.measure("connection_before", old_conn)

    # Drain existing lines so we only match resubscription lines emitted after closing.
    start_idx = len(case.tail.drain())

    def new_lines():
        return case.tail.drain()[start_idx:]

    t0 = time.time()
    c._rabbit("DELETE", "/connections/" + urllib.parse.quote(old_conn, safe=""), ok=(200, 204))

    lost = c.poll_soft(
        lambda: [ln for ln in new_lines() if SUB_LOST_MSG in ln],
        cfg["timeout_s"], 0.5,
    ) or []
    restored = c.poll_soft(
        lambda: [ln for ln in new_lines() if SUB_RESTORED_MSG in ln],
        max(1.0, cfg["timeout_s"] - (time.time() - t0)), 0.5,
    ) or []
    elapsed = round(time.time() - t0, 1)

    case.measure("resubscribe_seconds", elapsed)
    case.check(f"el log dice «{SUB_LOST_MSG}»", True, bool(lost),
               evidence=lost[-1] if lost else None)
    case.check(f"el log dice «{SUB_RESTORED_MSG}» en < {cfg['timeout_s']} s",
               True, bool(restored) and elapsed < cfg["timeout_s"],
               evidence=restored[-1] if restored else None)

    consumers_after = c.poll_soft(
        lambda: [row for row in _material_consumers(cfg["consumer_tag"], cfg["queue"])
                 if row.get("connection_name") and row.get("connection_name") != old_conn],
        20, 1.0,
    ) or _material_consumers(cfg["consumer_tag"], cfg["queue"])
    case.measure("consumers_after", consumers_after)
    case.check("vuelve a haber 1 consumidor en la cola de material",
               1, len(consumers_after), evidence=consumers_after)
    if consumers_after:
        case.check("la nueva conexión es distinta a la cerrada",
                   True, consumers_after[0].get("connection_name") != old_conn,
                   evidence=consumers_after[0])
    case.check("las tres colas muertas quedan como estaban", dead_before, dead_letter_depths())


# ---------------------------------------------------------------- CLI

def _parse_cases(args):
    if bool(args.cases) == args.no_model:
        raise e2e_env.UsageError("give exactly one of --cases or --no-model (or --list)")
    if args.no_model:
        return [n for n in ORDER if not CASES[n]["needs_model"] and n != "PZ1"]
    names = [n.strip() for n in args.cases.split(",") if n.strip()]
    unknown = [n for n in names if n not in CASES]
    if unknown or not names:
        raise e2e_env.UsageError("unknown case(s): " + ", ".join(unknown))
    if ("PZ1" in names) != ("PZ2" in names):
        raise e2e_env.UsageError("PZ1 and PZ2 must run together (--cases PZ1,PZ2)")
    if "PZ1" in names and names.index("PZ1") > names.index("PZ2"):
        raise e2e_env.UsageError("PZ1 must come before PZ2 (--cases PZ1,PZ2)")
    return names


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    parser.add_argument("--cases", help="comma-separated: PZ1,PZ2 or PZ3")
    parser.add_argument("--no-model", action="store_true",
                        help="run only PZ3 (does not need a model)")
    parser.add_argument("--out-dir", help="required to run: one folder per run is created in it")
    parser.add_argument("--timeout-min", type=int, help="timeout in minutes for PZ2")
    parser.add_argument("--list", action="store_true", help="list the cases and exit")
    args = parser.parse_args(argv)
    if args.list:
        for name in ORDER:
            mark = "modelo" if CASES[name]["needs_model"] else "sin modelo"
            print(f"{name:5} {mark:10} {CASES[name]['title']}")
        return e2e_env.EXIT_OK
    try:
        names = _parse_cases(args)
        e2e_env.check_out_dir(args.out_dir)
        e2e_env.enforce_guard()
        e2e_env.require_external_paths()
        run_dir = e2e_env.new_run_dir(args.out_dir)
    except e2e_env.UsageError as err:
        print(f"usage: {err}", file=sys.stderr)
        return e2e_env.EXIT_USAGE
    except e2e_env.GuardError as err:
        print(f"guard: {err}", file=sys.stderr)
        return e2e_env.EXIT_GUARD
    except e2e_env.MissingPathError as err:
        print(f"environment: {err}", file=sys.stderr)
        return e2e_env.EXIT_FAILED

    print(f"run folder: {run_dir}")
    summaries = []
    ran_pair = False
    for name in names:
        if name in ("PZ1", "PZ2"):
            if ran_pair:
                continue
            ran_pair = True
            pair_summaries = run_pz1_pz2(run_dir, timeout_min=args.timeout_min)
            for summary in pair_summaries:
                print(json.dumps(summary, ensure_ascii=False))
                summaries.append(summary)
        elif name == "PZ3":
            cfg = CASES["PZ3"]
            summary = c.run_case("PZ3", cfg["title"], case_pz3, run_dir, cfg["needs_model"])
            print(json.dumps(summary, ensure_ascii=False))
            summaries.append(summary)
    print(e2e_env.unmet_line(summaries))
    return e2e_env.exit_code(summaries)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
