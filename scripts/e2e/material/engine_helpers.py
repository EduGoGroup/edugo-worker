"""Pure helpers of `engine_cases.py`: no I/O, no worker, no double.

Only Python 3 standard library. They live apart so `engine_cases.py` stays under the
600-line cap; `engine_cases.py` re-exports them under the same names.
"""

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
