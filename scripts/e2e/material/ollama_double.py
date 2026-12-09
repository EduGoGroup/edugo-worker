"""Doble HTTP determinista de Ollama para pruebas E2E del motor de flujo.

Solo biblioteca estándar de Python 3. Sirve en 127.0.0.1:0 sobre ThreadingHTTPServer
los endpoints /api/version, /api/tags, /api/ps, /api/embed y /api/generate,
identifica cada tipo de llamada del worker, registra contadores seguros entre hilos
y permite inyectar bucles de repetición (HTTP 500) y caídas de socket en vuelo.
"""
import hashlib
import http.server
import json
import re
import socket
import threading
import time

QUESTION_TYPES = (
    "multiple_choice",
    "multiple_select",
    "true_false",
    "short_answer",
    "open_ended",
)

EMBED_DIM = 1024

_CHUNK_DELIM_RE = re.compile(r"<<<\n(.*?)\n>>>", re.DOTALL)
_TOPIC_IDX_RE = re.compile(r"Tema del trozo (\d+)")
_IDEA_IDX_RE = re.compile(r"Idea principal (\d+)-")


def _extract_chunk_text(prompt):
    matches = _CHUNK_DELIM_RE.findall(prompt)
    if matches:
        return matches[-1]
    return prompt


def _extract_ideas(prompt):
    ideas = []
    in_main = False
    for line in prompt.splitlines():
        stripped = line.strip()
        if stripped == "IDEAS PRINCIPALES:":
            in_main = True
            continue
        if in_main:
            if not stripped:
                break
            if stripped.startswith("- "):
                ideas.append(stripped[2:].strip())
            elif stripped.startswith("IDEAS SECUNDARIAS:"):
                break
    return ideas


# Section header of the student's answer in both review prompts (BuildReviewPrompt, short
# and open). The judge_pair prompt names its input "FRAGMENTO DEL ALUMNO" instead, and the
# review schema for short answers is byte-identical to judge_pair's, so the prompt is the
# only thing that tells them apart.
_REVIEW_ANSWER_MARK = "RESPUESTA DEL ALUMNO (texto a evaluar"

# Output keys that only the question preparation prompts ask for (BuildPrepPrompt). The
# open_ended one also asks for main_ideas/secondary_ideas, so it must be recognised before
# digest_ideas.
_PREP_OPEN_ENDED_MARK = "question_intent"
_PREP_SHORT_ANSWER_MARK = "content_kind"


def _classify_generate(payload):
    """Clasifica un POST /api/generate en su kind de llamada del worker."""
    fmt = payload.get("format")
    prompt = payload.get("prompt", "")
    if fmt is None and prompt == "":
        return "warmup", None

    if isinstance(fmt, dict):
        props = fmt.get("properties") or {}
        if "candidates" in props:
            items = props["candidates"].get("items") or {}
            qtype = (
                (items.get("properties") or {})
                .get("question_type", {})
                .get("enum", ["unknown"])[0]
            )
            return f"propose_{qtype}", qtype
        if set(props.keys()) == {"verdict"}:
            enum = props["verdict"].get("enum") or []
            if "supported" in enum or "unsupported" in enum:
                return "verify_candidate", None
            return "check_criterion", None
        if "verdict" in props and "score" in props:
            # Review first: judge_pair never allows "partial" and never carries the
            # review's answer header. Anything else with this schema stays judge_pair.
            enum = props["verdict"].get("enum") or []
            if "partial" in enum or _REVIEW_ANSWER_MARK in prompt:
                return "review_answer", None
            return "judge_pair", None

    if fmt == "json":
        # Preparation first: the open_ended prompt also names main_ideas/secondary_ideas.
        if _PREP_OPEN_ENDED_MARK in prompt:
            return "prepare_question", "open_ended"
        if _PREP_SHORT_ANSWER_MARK in prompt:
            return "prepare_question", "short_answer"
        if "chunk_topic" in prompt:
            return "digest_summary", None
        if "main_ideas" in prompt and "secondary_ideas" in prompt:
            return "digest_ideas", None
        if "central|peripheral|unanswerable" in prompt:
            return "score_relevance", None

    return "unknown", None


def _build_candidate(qtype, chunk_idx, ideas):
    tag = f"bloque {chunk_idx if chunk_idx is not None else 0}"
    src = ideas[:2] if ideas else [f"Idea principal {chunk_idx if chunk_idx is not None else 0}-1 del material."]
    if qtype == "multiple_choice":
        opt0 = f"Definición exacta del {tag}"
        return {
            "version": 1,
            "question_type": "multiple_choice",
            "question_text": f"¿Cuál alternativa corresponde al concepto central del {tag}?",
            "options": [
                opt0,
                f"Variante descartada alfa del {tag}",
                f"Alternativa secundaria beta del {tag}",
                f"Hipótesis opuesta gamma del {tag}",
            ],
            "correct_answer": opt0,
            "explanation": f"El concepto central corresponde a {opt0}.",
            "source_ideas": src[:1],
        }
    if qtype == "multiple_select":
        opt0 = f"Primer componente clave del {tag}"
        opt1 = f"Segundo componente clave del {tag}"
        return {
            "version": 1,
            "question_type": "multiple_select",
            "question_text": f"¿Qué componentes integran el proceso descrito en el {tag}?",
            "options": [
                opt0,
                opt1,
                f"Factor ajeno delta del {tag}",
                f"Elemento excluido epsilon del {tag}",
            ],
            "correct_answer": [opt0, opt1],
            "explanation": f"Los componentes correctos son {opt0} y {opt1}.",
            "source_ideas": src,
        }
    if qtype == "true_false":
        return {
            "version": 1,
            "question_type": "true_false",
            "question_text": f"La propiedad fundamental estudiada en el {tag} se cumple de forma directa.",
            "correct_answer": "true",
            "explanation": f"La afirmación coincide con las ideas del {tag}.",
            "source_ideas": src[:1],
        }
    if qtype == "short_answer":
        return {
            "version": 1,
            "question_type": "short_answer",
            "question_text": f"¿Qué término nombra la unidad principal del {tag}?",
            "correct_answer": f"unidad {tag}",
            "explanation": f"La unidad principal se denomina unidad {tag}.",
            "source_ideas": src[:1],
        }
    return {
        "version": 1,
        "question_type": "open_ended",
        "question_text": f"Explica el mecanismo y las consecuencias del fenómeno del {tag}.",
        "explanation": f"Debe mencionar: el mecanismo principal y sus consecuencias en el {tag}.",
        "source_ideas": src,
    }


def _generate_response_obj(kind, extra, chunk_idx, prompt):
    cidx = 0 if chunk_idx is None else chunk_idx
    if kind == "warmup":
        return {"response": "", "done": True, "done_reason": "load"}
    if kind == "digest_summary":
        body = {
            "version": 1,
            "chunk_topic": f"Tema del trozo {cidx}",
            "summary": f"Resumen breve del trozo {cidx}.",
        }
    elif kind == "digest_ideas":
        body = {
            "version": 1,
            "main_ideas": [
                f"Idea principal {cidx}-1 del material.",
                f"Idea principal {cidx}-2 del material.",
            ],
            "secondary_ideas": [f"Detalle secundario {cidx}-1."],
        }
    elif kind.startswith("propose_"):
        qtype = extra
        ideas = _extract_ideas(prompt)
        body = {"candidates": [_build_candidate(qtype, cidx, ideas)]}
    elif kind == "verify_candidate":
        body = {"verdict": "supported"}
    elif kind == "judge_pair":
        body = {"verdict": "incorrect", "score": 0, "feedback": "distintas"}
    elif kind == "review_answer":
        body = {"verdict": "incorrect", "score": 0, "feedback": "no equivale a la esperada"}
    elif kind == "score_relevance":
        body = {"category": "central", "rationale": "idea central"}
    elif kind == "prepare_question":
        if extra == "short_answer":
            body = {
                "version": 1,
                "question_type": "short_answer",
                "content_kind": "term",
                "items": ["dato"],
                "items_verbatim": ["Dato"],
                "unit": None,
            }
        else:
            body = {
                "version": 1,
                "question_type": "open_ended",
                "question_intent": "Evaluar comprensión del fenómeno",
                "main_ideas": ["Mecanismo principal"],
                "secondary_ideas": [],
                "valid_variants": [],
                "criteria": ["Menciona el mecanismo principal"],
            }
    else:
        body = {"ok": True}

    return {
        "response": json.dumps(body, ensure_ascii=False),
        "done": True,
        "done_reason": "stop",
        "eval_count": 32,
        "prompt_eval_count": 64,
    }


class _DoubleServer(http.server.ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, server_address, handler_cls, double):
        self.double = double
        super().__init__(server_address, handler_cls)


class _DoubleHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, format, *args):  # noqa: A002 - silence server logs
        pass

    def _send_json(self, status, obj):
        raw = json.dumps(obj, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _send_text(self, status, text):
        raw = text.encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "text/plain; charset=utf-8")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _abort_socket(self):
        self.close_connection = True
        try:
            self.connection.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        try:
            self.connection.close()
        except OSError:
            pass

    def do_GET(self):  # noqa: N802
        double = self.server.double
        path = self.path.split("?", 1)[0]
        if not double.is_up():
            self._send_json(503, {"error": "double is down"})
            return
        if path == "/api/version":
            self._send_json(200, {"version": "0.34.4-double"})
            return
        if path in ("/api/tags", "/api/ps"):
            self._send_json(200, {"models": []})
            return
        self._send_json(404, {"error": f"unknown path {path}"})

    def do_POST(self):  # noqa: N802
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length) if length > 0 else b"{}"
        try:
            payload = json.loads(raw.decode("utf-8"))
        except (UnicodeDecodeError, json.JSONDecodeError):
            self._send_json(400, {"error": "invalid json"})
            return

        double = self.server.double
        path = self.path.split("?", 1)[0]
        if path == "/api/embed":
            status, body = double._handle_embed(payload)
            self._send_json(status, body)
            return
        if path == "/api/generate":
            action, status, body = double._handle_generate(payload)
            if action == "abort":
                self._abort_socket()
                return
            if action == "text":
                self._send_text(status, body)
                return
            self._send_json(status, body)
            return
        self._send_json(404, {"error": f"unknown path {path}"})


class OllamaDouble:
    """Doble HTTP local de Ollama para pruebas deterministas del motor."""

    def __init__(self, host="127.0.0.1", port=0):
        self._host = host
        self._port = port
        self._lock = threading.Lock()
        self._server = None
        self._thread = None
        self.reset()

    @property
    def url(self):
        if self._server is None:
            return None
        return f"http://{self._host}:{self._server.server_port}"

    def start(self):
        if self._server is not None:
            return self.url
        self._server = _DoubleServer((self._host, self._port), _DoubleHandler, self)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()
        return self.url

    def stop(self):
        if self._server is None:
            return
        srv = self._server
        self._server = None
        srv.shutdown()
        srv.server_close()
        if self._thread is not None:
            self._thread.join(timeout=5)
            self._thread = None

    def __enter__(self):
        self.start()
        return self

    def __exit__(self, exc_type, exc, tb):
        self.stop()

    def reset(self):
        with self._lock:
            self._up = True
            self._delay_s = 0.0
            self._loop_chunks = {}
            self._drop_on_relevance = None
            self._relevance_seen = 0
            self._digest_keys = {}
            self._next_chunk_idx = 0
            self._current_chunk_idx = None
            self._embed_index = {}
            self._calls = []
            self._by_kind = {}

    def is_up(self):
        with self._lock:
            return self._up

    def bring_down(self):
        with self._lock:
            self._up = False

    def bring_up(self):
        with self._lock:
            self._up = True

    def set_delay(self, seconds):
        with self._lock:
            self._delay_s = max(0.0, float(seconds))

    def set_loop_chunk(self, chunk_idx, types=None):
        with self._lock:
            if types is None:
                self._loop_chunks[int(chunk_idx)] = None
            else:
                self._loop_chunks[int(chunk_idx)] = set(types)

    def set_drop_on_relevance(self, call_k):
        with self._lock:
            self._drop_on_relevance = int(call_k) if call_k is not None else None
            self._relevance_seen = 0

    def snapshot(self):
        with self._lock:
            counts = dict(self._by_kind)
            return {
                "up": self._up,
                "total_calls": len(self._calls),
                "by_kind": counts,
                "call_counts": counts,
                "calls": [dict(c) for c in self._calls],
            }

    def _record_locked(self, kind, chunk_idx, options, model, status):
        self._by_kind[kind] = self._by_kind.get(kind, 0) + 1
        entry = {
            "seq": len(self._calls) + 1,
            "kind": kind,
            "chunk_idx": chunk_idx,
            "temperature": options.get("temperature"),
            "seed": options.get("seed"),
            "num_predict": options.get("num_predict"),
            "model": model,
            "status": status,
        }
        self._calls.append(entry)

    def _resolve_chunk_locked(self, kind, prompt, options):
        if kind == "digest_summary":
            chunk_text = _extract_chunk_text(prompt)
            key = hashlib.sha256(chunk_text.encode("utf-8")).hexdigest()
            if key in self._digest_keys:
                idx = self._digest_keys[key]
            else:
                # Si es primer intento (sin seed) o clave nueva, asigna índice nuevo.
                idx = self._next_chunk_idx
                self._next_chunk_idx += 1
                self._digest_keys[key] = idx
            self._current_chunk_idx = idx
            return idx
        if kind == "digest_ideas":
            chunk_text = _extract_chunk_text(prompt)
            key = hashlib.sha256(chunk_text.encode("utf-8")).hexdigest()
            if key in self._digest_keys:
                return self._digest_keys[key]
            return self._current_chunk_idx
        if kind.startswith("propose_"):
            m = _TOPIC_IDX_RE.search(prompt)
            if m:
                return int(m.group(1))
            m = _IDEA_IDX_RE.search(prompt)
            if m:
                return int(m.group(1))
            return self._current_chunk_idx
        if kind == "verify_candidate":
            m = _IDEA_IDX_RE.search(prompt)
            if m:
                return int(m.group(1))
            return self._current_chunk_idx
        return None

    def _handle_embed(self, payload):
        raw_input = payload.get("input", [])
        if isinstance(raw_input, str):
            texts = [raw_input]
        else:
            texts = list(raw_input)
        model = payload.get("model", "")
        with self._lock:
            if not self._up:
                self._record_locked("embed", None, {}, model, 503)
                return 503, {"error": "double is down"}
            vectors = []
            for txt in texts:
                if txt not in self._embed_index:
                    self._embed_index[txt] = len(self._embed_index)
                idx = self._embed_index[txt]
                vec = [0.0] * EMBED_DIM
                if idx == 2:
                    # Cosine 0.80 against idx 0 ([1,0,...]) puts pair (0,2) in the dedupe
                    # gray zone [0.50, 0.93) while staying orthogonal to idx 1 and idx >= 3.
                    vec[0] = 0.8
                    vec[2] = 0.6
                else:
                    vec[idx % EMBED_DIM] = 1.0
                vectors.append(vec)
            self._record_locked("embed", None, {}, model, 200)
            return 200, {"model": model, "embeddings": vectors}

    def _handle_generate(self, payload):
        kind, extra = _classify_generate(payload)
        prompt = payload.get("prompt", "")
        options = payload.get("options") or {}
        model = payload.get("model", "")

        with self._lock:
            delay_s = self._delay_s
            if not self._up:
                self._record_locked(kind, None, options, model, 503)
                return "json", 503, {"error": "double is down"}

            chunk_idx = self._resolve_chunk_locked(kind, prompt, options)

            if kind == "score_relevance":
                self._relevance_seen += 1
                if (
                    self._drop_on_relevance is not None
                    and self._relevance_seen == self._drop_on_relevance
                ):
                    self._up = False
                    self._drop_on_relevance = None
                    self._record_locked(kind, chunk_idx, options, model, None)
                    return "abort", 0, None

            if kind.startswith("propose_") and chunk_idx in self._loop_chunks:
                loop_types = self._loop_chunks[chunk_idx]
                if loop_types is None or extra in loop_types:
                    self._record_locked(kind, chunk_idx, options, model, 500)
                    return "text", 500, "token repeat limit reached"

            self._record_locked(kind, chunk_idx, options, model, 200)

        if delay_s > 0 and kind != "warmup":
            time.sleep(delay_s)

        return "json", 200, _generate_response_obj(kind, extra, chunk_idx, prompt)
