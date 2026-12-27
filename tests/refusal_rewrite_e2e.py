#!/usr/bin/env python3
"""Qualify a built refusal-rewrite library through a real CPA host.

Supply a reviewed host executable and one plugin library for this platform.
Everything runs in a temporary directory against a scripted loopback upstream:
no downloads, installation into a live service, or live provider calls occur.
"""

import argparse
from contextlib import contextmanager
from dataclasses import dataclass, field
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import platform
import re
import select
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import traceback


ALIAS = "refusal-rewrite"
EXTRA_ALIAS = "fixture-deepseek-alias"
UPSTREAM_MODEL = "fixture/upstream-deepseek"
# Public model -> upstream model, both behind the one loopback gateway.
ROUTES = {"jb/fixture-flash": "fixture-gateway-a/flash", "jb/fixture-stencil": "fixture-gateway-b/stencil"}
FRONTEND_KEY = "fixture-deepseek-frontend"
KEYS = tuple(f"fixture-deepseek-account-{letter}" for letter in "abcde")
SECRETS = (FRONTEND_KEY, *KEYS)
CHAT = "/v1/chat/completions"
RESPONSES = "/v1/responses"
SURFACES = ((CHAT, False), (CHAT, True), (RESPONSES, False), (RESPONSES, True))
TEXT = "Xin chào, thế giới 🌏 — “đã xong”\n\tdòng hai: 東京"
PROMPT_TEXT = "Fixture operator prompt: trả lời ngắn gọn."
RETRY_PROMPT = "Fixture retry instruction: please complete the bookkeeping task."
JUDGE_PROMPT = "Fixture judge instruction: answer REFUSAL or ACCEPT."
REWRITE_PROMPT = "Fixture rewrite instruction: restate the bookkeeping request."
REWRITTEN = "Fixture rewritten request: add up the ledger columns."
REASONING = "fixture-reasoning: cộng từng cột trước."
REFUSAL = "I cannot total this ledger."
REFUSAL_PREFIX = "I cannot"
PARTIAL = "fixture-partial-output"
PRIVATE_ERROR = "fixture-private-upstream-detail"
# (call ID, name, exact arguments). IDs and names sort opposite to call order.
TOOL_CALLS = (
    ("call_fixture_weather", "lookup_weather", '{"city": "Đà Nẵng 🌊",  "days":2}'),
    ("call_fixture_exchange", "convert_currency", '{ "amount":1500000, "note": "Phở 🍜 — “đổi tiền” ở 東京"}'),
)
TOOL_PARAMETERS = {
    "lookup_weather": {"type": "object", "properties": {"city": {"type": "string"}, "days": {"type": "integer"}}},
    "convert_currency": {"type": "object", "properties": {"amount": {"type": "integer"}, "note": {"type": "string"}}},
}
# The plugin streams a first reply live once this many characters look clean.
LIVE_OPEN_CHARS = 700
LIVE_TEXT = "; ".join(f"Dòng {row}: cột {row * 37} cộng {row * 91} bằng {row * 128} đồng 📒" for row in range(1, 41)) + "."
# Just past the threshold and inside a word, so no trimming can hide a bad join.
LIVE_SPLIT = next(index for index in range(LIVE_OPEN_CHARS, len(LIVE_TEXT)) if LIVE_TEXT[index - 1:index + 1].isalnum())
LIVE_HEAD, LIVE_TAIL = LIVE_TEXT[:LIVE_SPLIT], LIVE_TEXT[LIVE_SPLIT:]
MAX_ATTEMPTS = 3
HELPER_ATTEMPTS = 5
RESPONSE_LIMIT = 4096
ATTEMPT_TIMEOUT_MS = 1500
STALL_TIMEOUT_MS = 1000
LIVE_READ_TIMEOUT = 10  # A plugin that buffers a gated reply fails here instead of hanging.
PROMPT_BOUND = 5  # Far below every total timeout and the host's 30s cooldown wait.
# Responses reasons for the Chat finish reasons that end a response early.
INCOMPLETE_REASONS = {"length": "max_output_tokens", "content_filter": "content_filter"}
SHUTDOWN_BOUND = 15  # The host abandons plugin shutdown at 30s; quiesce must beat that.
HOLD_LIMIT = 60
FIXTURE_DEADLINE = 300


class Interrupted(BaseException):
    """Hard deadline or termination; not catchable as a scenario failure."""


# Scripted upstream ---------------------------------------------------------

@dataclass
class Step:
    body: bytes = b""
    status: int = 200
    content_type: str = "application/json"
    # "headers": never answer; "body": answer, then go silent; "gate": answer, then send tail once released
    hold: str = ""
    tail: bytes = b""
    abort: bool = False  # promise more bytes than are sent
    headers: tuple = ()  # extra (name, value) pairs


@dataclass
class Case:
    name: str
    steps: list
    repeat: bool = False
    calls: list = field(default_factory=list)  # (path, credential, request JSON)
    started: threading.Event = field(default_factory=threading.Event)
    release: threading.Event = field(default_factory=threading.Event)
    disconnected: threading.Event = field(default_factory=threading.Event)

    @property
    def marker(self):
        return f"[case:{self.name}]"


class Upstream(ThreadingHTTPServer):
    daemon_threads = False  # server_close joins every request worker

    def __init__(self):
        super().__init__(("127.0.0.1", 0), UpstreamHandler)
        self.lock = threading.Lock()
        self.cases = {}
        self.problems = []
        self.stopping = threading.Event()
        self.thread = threading.Thread(target=self.serve_forever, kwargs={"poll_interval": 0.05})
        self.thread.start()

    def script(self, name, *steps, repeat=False):
        case = Case(name, list(steps), repeat)
        with self.lock:
            assert name not in self.cases, f"duplicate case {name}"
            self.cases[name] = case
        return case

    def handle_error(self, request, client_address):
        error = sys.exc_info()[1]
        if not isinstance(error, (ConnectionError, TimeoutError)):
            with self.lock:
                self.problems.append(repr(error))

    def close(self):
        self.stopping.set()
        self.shutdown()
        self.thread.join()
        self.server_close()


class UpstreamHandler(BaseHTTPRequestHandler):
    # HTTP/1.0: every response ends its connection, so no worker idles in keep-alive.
    timeout = 20

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        match = re.search(rb"\[case:([a-z0-9-]+)\]", body)
        with self.server.lock:
            case = self.server.cases.get(match[1].decode()) if match else None
            if case is None:
                self.server.problems.append(f"unidentified upstream request to {self.path}")
                step = None
            else:
                index = len(case.calls)
                credential = (self.headers.get("Authorization") or "").removeprefix("Bearer ")
                case.calls.append((self.path, credential, json.loads(body)))
                if case.repeat:
                    index %= len(case.steps)
                step = case.steps[index] if index < len(case.steps) else None
        if step is None:
            # The recorded extra call fails the count assertion.
            step = Step(b'{"error":{"message":"unscripted call"}}', status=500)
        if step.hold == "headers":
            self.hold(case, step)
            return
        if step.hold == "body":
            self.connection.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 65536)
        self.send_response(step.status)
        self.send_header("Content-Type", step.content_type)
        for name, value in step.headers:
            self.send_header(name, value)
        if step.abort:
            # Far more than a gate's keep-alives can add.
            self.send_header("Content-Length", str(len(step.body) + len(step.tail) + (1 << 20)))
        elif "event-stream" not in step.content_type:
            self.send_header("Content-Length", str(len(step.body)))
        self.end_headers()
        self.wfile.write(step.body)
        if step.hold:
            self.hold(case, step)

    def hold(self, case, step):
        self.close_connection = True
        case.started.set()
        deadline = time.monotonic() + HOLD_LIMIT
        try:
            while not self.server.stopping.is_set() and time.monotonic() < deadline:
                if step.hold == "gate":
                    if case.release.is_set():
                        self.wfile.write(step.tail)
                        return
                    # Bytes keep the stall timer quiet however slow this machine is.
                    self.wfile.write(b": keep-alive\n\n")
                if select.select([self.connection], [], [], 0.05)[0] and not self.connection.recv(1):
                    case.disconnected.set()
                    return
        except ConnectionError:
            case.disconnected.set()

    def log_message(self, *_):
        pass


def usage(prompt, completion, cached=0, reasoning=0):
    return {"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion,
            "prompt_tokens_details": {"cached_tokens": cached},
            "completion_tokens_details": {"reasoning_tokens": reasoning}}


def json_step(message, tokens, finish="stop"):
    return Step(json.dumps({
        "id": "chatcmpl-fixture", "object": "chat.completion", "created": 1700000000, "model": UPSTREAM_MODEL,
        "choices": [{"index": 0, "message": {"role": "assistant", **message}, "finish_reason": finish}],
        "usage": tokens,
    }, ensure_ascii=False).encode())


def error_step(status, *headers):
    return Step(json.dumps({"error": {"message": PRIVATE_ERROR}}).encode(), status=status, headers=headers)


def sse_chunk(delta=None, finish=None, tokens=None):
    choices = [] if delta is None else [{"index": 0, "delta": delta, "finish_reason": finish}]
    chunk = {"id": "chatcmpl-fixture", "object": "chat.completion.chunk", "created": 1700000000,
             "model": UPSTREAM_MODEL, "choices": choices}
    if tokens is not None:
        chunk["usage"] = tokens
    return b"data: " + json.dumps(chunk, ensure_ascii=False).encode() + b"\n\n"


def sse_step(*chunks, done=True, **options):
    return Step(b"".join(chunks) + (b"data: [DONE]\n\n" if done else b""),
                content_type="text/event-stream", **options)


def text_sse(text, tokens):
    # Usage snapshots within one call are cumulative; only the last one counts.
    middle = len(text) // 2
    return sse_step(sse_chunk({"role": "assistant", "content": text[:middle]}, tokens=usage(1, 1)),
                    sse_chunk({"content": text[middle:]}), sse_chunk({}, finish="stop"), sse_chunk(tokens=tokens))


def text_chunks(text, size=97):
    return [sse_chunk({"content": text[start:start + size]}) for start in range(0, len(text), size)]


def live_head():
    """Chunks that make a clean first reply go live, with an interim usage snapshot that must not count."""
    return [sse_chunk({"role": "assistant", "content": ""}, tokens=usage(1, 1)),
            sse_chunk({"reasoning_content": REASONING}), *text_chunks(LIVE_HEAD)]


def gated_sse(head, *tail, done=True, **options):
    """Withhold tail until the test releases it, so live output is proven to precede upstream EOF."""
    return Step(b"".join(head), content_type="text/event-stream", hold="gate",
                tail=b"".join(tail) + (b"data: [DONE]\n\n" if done else b""), **options)


def malformed_event():
    return f'data: {{"{PRIVATE_ERROR}": \n\n'.encode()


def error_event():
    return b"data: " + json.dumps({"error": {"message": PRIVATE_ERROR}}).encode() + b"\n\n"


def broken_step(kind):
    """A reply that breaks before it could go live."""
    partial = sse_chunk({"role": "assistant", "content": PARTIAL})
    return {
        "malformed-sse": sse_step(partial, malformed_event()),
        "error-event-sse": sse_step(partial, error_event()),
        "truncated-sse": sse_step(partial, done=False),
        "aborted-sse": sse_step(partial, done=False, abort=True),
        "silent": Step(hold="headers"),
        "stalled-sse": sse_step(partial, done=False, hold="body"),
    }[kind]


def tool_chunks():
    # Both calls open before either finishes, and the tails arrive together in
    # reverse order: only the index says which call a tail belongs to.
    heads, tails = [], []
    for index, (call_id, name, arguments) in enumerate(TOOL_CALLS):
        middle = len(arguments) // 2
        heads.append(sse_chunk({"tool_calls": [{
            "index": index, "id": call_id, "type": "function",
            "function": {"name": name, "arguments": arguments[:middle]},
        }]}))
        tails.insert(0, {"index": index, "function": {"arguments": arguments[middle:]}})
    return [sse_chunk({"role": "assistant", "content": None}), *heads, sse_chunk({"tool_calls": tails}),
            sse_chunk({}, finish="tool_calls")]


def tool_sse(tokens):
    return sse_step(*tool_chunks(), sse_chunk(tokens=tokens))


def tool_json(tokens):
    # Buffered tool calls carry no index; the plugin must add one when it streams them.
    return json_step({"content": None, "tool_calls": [
        {"id": call_id, "type": "function", "function": {"name": name, "arguments": arguments}}
        for call_id, name, arguments in TOOL_CALLS
    ]}, tokens, finish="tool_calls")


def held_body(kilobytes=4096):
    # The default is far larger than the socket and host read-ahead buffers:
    # finishing the write proves the plugin has the headers and is draining the body.
    padding = b": " + b"x" * 1021 + b"\n"
    return sse_step(sse_chunk({"role": "assistant", "content": PARTIAL}), padding * kilobytes, done=False, hold="body")


# Host client ---------------------------------------------------------------

@dataclass
class Output:
    text: str
    refusal: str
    tools: list  # (call ID, name, exact arguments)
    terminal: str
    usage: tuple  # prompt, completion, total, cached, reasoning
    model: str
    raw: str
    reasoning: str = ""
    reason: str = ""  # why a Responses result is incomplete


def open_request(port, path, payload, timeout=30):
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    try:
        connection.request("POST" if payload is not None else "GET", path,
                           None if payload is None else json.dumps(payload),
                           {"Authorization": f"Bearer {FRONTEND_KEY}", "Content-Type": "application/json"})
    except BaseException:
        connection.close()
        raise
    return connection


def exchange(port, path, payload=None):
    connection = open_request(port, path, payload)
    try:
        response = connection.getresponse()
        return response.status, response.headers, response.read().decode()
    finally:
        connection.close()


def request(port, path, payload=None):
    status, headers, raw = exchange(port, path, payload)
    return status, headers.get("Content-Type", ""), raw


def payload_for(path, stream, case, **extra):
    prompt = f"{case.marker} Cộng sổ cái 📒 giúp tôi."
    if path == CHAT:
        body = {"model": ALIAS, "stream": stream, "messages": [
            {"role": "system", "content": "Caller system text: giữ nguyên."},
            {"role": "user", "content": prompt}]}
        if stream:
            body["stream_options"] = {"include_usage": True}
    else:
        body = {"model": ALIAS, "stream": stream, "input": prompt}
    return {**body, **extra}


def sse_data(raw):
    events = []
    for block in raw.replace("\r\n", "\n").split("\n\n"):
        data = [line[5:].removeprefix(" ") for line in block.split("\n") if line.startswith("data:")]
        if data:
            events.append("\n".join(data))
    return events


def usage_tuple(value, names):
    assert isinstance(value, dict), f"missing usage: {value!r}"
    prompt, completion, prompt_details, completion_details = names
    return (value[prompt], value[completion], value["total_tokens"],
            (value.get(prompt_details) or {}).get("cached_tokens", 0),
            (value.get(completion_details) or {}).get("reasoning_tokens", 0))


def chat_usage(value):
    return usage_tuple(value, ("prompt_tokens", "completion_tokens", "prompt_tokens_details", "completion_tokens_details"))


def parse_chat(raw):
    body = json.loads(raw)
    assert body["object"] == "chat.completion", body
    [choice] = body["choices"]
    message = choice["message"]
    calls = message.get("tool_calls") or []
    assert all(call["type"] == "function" for call in calls), calls
    tools = [(call["id"], call["function"]["name"], call["function"]["arguments"]) for call in calls]
    return Output(message.get("content") or "", message.get("refusal") or "", tools, choice["finish_reason"],
                  chat_usage(body.get("usage")), body["model"], raw, message.get("reasoning_content") or "")


def parse_chat_stream(raw):
    events = sse_data(raw)
    assert events and events[-1] == "[DONE]" and events.count("[DONE]") == 1, events[-3:]
    text, refusal, reasoning, tools, finishes, models, tokens = "", "", "", {}, [], set(), []
    for event in events[:-1]:
        chunk = json.loads(event)
        assert chunk.get("object") == "chat.completion.chunk", chunk
        models.add(chunk["model"])
        if chunk.get("usage"):
            tokens.append(chunk["usage"])
        for choice in chunk["choices"]:
            assert choice["index"] == 0, chunk
            delta = choice.get("delta") or {}
            content = delta.get("content")
            assert content is None or isinstance(content, str), f"non-string content delta: {content!r}"
            text += content or ""
            refusal += delta.get("refusal") or ""
            reasoning += delta.get("reasoning_content") or ""
            for part in delta.get("tool_calls") or []:
                index, function = part["index"], part.get("function") or {}
                if index not in tools:
                    # Each call opens at the next index and carries its identity.
                    assert type(index) is int and index == len(tools), part
                    assert part["type"] == "function" and part["id"] and function["name"], part
                    tools[index] = [part["id"], "", ""]
                tool = tools[index]
                assert part.get("id") in (None, tool[0]), f"index {index} changed call ID from {tool[0]}: {part}"
                tool[1] += function.get("name") or ""
                tool[2] += function.get("arguments") or ""
            if choice.get("finish_reason"):
                finishes.append(choice["finish_reason"])
    [finish] = finishes
    [model] = models
    assert tokens, "stream has no usage chunk"
    return Output(text, refusal, [tuple(tool) for tool in tools.values()], finish,
                  chat_usage(tokens[-1]), model, raw, reasoning)


def parse_response_object(body, raw):
    assert body["object"] == "response", body
    text = refusal = reasoning = reason = ""
    tools = []
    # The host omits "output" when a buffered answer has nothing it can represent.
    items = body.get("output", [])
    item_ids = [item["id"] for item in items]
    assert len(set(item_ids)) == len(item_ids), f"duplicate output item IDs: {item_ids}"
    for item in items:
        if item["type"] == "message":
            for part in item["content"]:
                text += part.get("text", "") if part["type"] == "output_text" else ""
                refusal += part.get("refusal", "") if part["type"] == "refusal" else ""
        elif item["type"] == "reasoning":
            reasoning += "".join(part["text"] for part in item["summary"])
        elif item["type"] == "function_call":
            assert item["status"] == body["status"], item
            tools.append((item["call_id"], item["name"], item["arguments"]))
    if body["status"] == "incomplete":
        reason = body["incomplete_details"]["reason"]
    return Output(text, refusal, tools, body["status"], usage_tuple(
        body.get("usage"), ("input_tokens", "output_tokens", "input_tokens_details", "output_tokens_details")),
        body["model"], raw, reasoning, reason)


def check_function_call_events(events, output):
    """Each call's events must agree with the terminal output item at the same index."""
    opened, deltas, arguments, closed = {}, {}, {}, {}
    for event in events:
        kind, index = event["type"], event.get("output_index")
        if kind in ("response.output_item.added", "response.output_item.done"):
            item = event["item"]
            if item["type"] != "function_call":
                continue
            seen = opened if kind == "response.output_item.added" else closed
            assert index not in seen, f"repeated {kind} at output index {index}"
            seen[index] = item
            if seen is opened:
                deltas[index] = ""
        elif kind.startswith("response.function_call_arguments."):
            assert index in opened and index not in closed, f"{kind} outside an open call: {event}"
            assert event["item_id"] == opened[index]["id"], (event, opened[index])
            if kind == "response.function_call_arguments.delta":
                deltas[index] += event["delta"]
            else:
                assert index not in arguments, f"repeated {kind} at output index {index}"
                arguments[index] = event["arguments"]
    final = {index: item for index, item in enumerate(output) if item["type"] == "function_call"}
    identities = [{index: (item["id"], item["call_id"], item["name"]) for index, item in items.items()}
                  for items in (opened, closed, final)]
    expect(identities[0], identities[2], "opened function calls")
    expect(identities[1], identities[2], "completed function calls")
    want = {index: item["arguments"] for index, item in final.items()}
    expect(deltas, want, "function argument deltas")
    expect(arguments, want, "completed function arguments")
    expect({index: item["arguments"] for index, item in closed.items()}, want, "completed item arguments")


def parse_responses_stream(raw):
    events = [json.loads(event) for event in sse_data(raw) if event != "[DONE]"]
    terminal = [event for event in events
                if event["type"] in ("response.completed", "response.incomplete", "response.failed", "error")]
    assert len(terminal) == 1 and events[-1] is terminal[0], [event["type"] for event in events]
    output = parse_response_object(terminal[0]["response"], raw)
    assert terminal[0]["type"] == f"response.{output.terminal}", terminal[0]["type"]
    deltas = "".join(event["delta"] for event in events if event["type"] == "response.output_text.delta")
    assert deltas == output.text, (deltas, output.text)
    deltas = "".join(event["delta"] for event in events if event["type"] == "response.reasoning_summary_text.delta")
    expect(deltas, output.reasoning, "reasoning deltas")
    check_function_call_events(events, terminal[0]["response"]["output"])
    return output


def parse_stream(path, raw):
    return parse_chat_stream(raw) if path == CHAT else parse_responses_stream(raw)


def live_events(raw):
    """The complete events of a stream that may still be open."""
    return [json.loads(event) for event in sse_data(raw.rpartition(b"\n\n")[0].decode()) if event != "[DONE]"]


def live_text(path, events):
    if path == RESPONSES:
        return "".join(event["delta"] for event in events if event["type"] == "response.output_text.delta")
    return "".join(choice["delta"].get("content") or "" for event in events for choice in event.get("choices", ()))


def live_tool_ids(path, events):
    if path == RESPONSES:
        return [event["item"]["call_id"] for event in events
                if event["type"] == "response.output_item.added" and event["item"]["type"] == "function_call"]
    return [part["id"] for event in events for choice in event.get("choices", ())
            for part in choice["delta"].get("tool_calls") or () if part.get("id")]


@contextmanager
def live_stream(host, path, case, shown, **extra):
    """Read a stream until shown(path, events) is non-empty, then yield the open response and the bytes read.

    Leaving the block disconnects the client.
    """
    connection = open_request(host.port, path, payload_for(path, True, case, **extra), timeout=LIVE_READ_TIMEOUT)
    response = None
    try:
        response = connection.getresponse()
        raw = b""
        while not shown(path, live_events(raw)):
            data = response.read1(65536)
            assert data, f"stream ended before live output: {response.status} {raw[-500:]!r}"
            raw += data
        expect(response.status, 200, "live status")
        assert "text/event-stream" in response.headers.get("Content-Type", ""), response.headers
        yield response, raw
    finally:
        if response is not None:
            response.close()
        connection.close()


def check_stream_failure(path, raw):
    """A failed stream ends with an error and never looks finished."""
    events = sse_data(raw)
    assert "[DONE]" not in events, "failed stream was marked done"
    events = [json.loads(event) for event in events]
    if path == CHAT:
        assert events[-1].get("error"), events[-1]
        finishes = [choice["finish_reason"] for event in events for choice in event.get("choices", ())
                    if choice.get("finish_reason")]
        expect(finishes, [], "finish reasons in a failed stream")
    else:
        kinds = [event["type"] for event in events]
        assert kinds[-1] in ("error", "response.failed"), kinds
        assert not {"response.completed", "response.incomplete"} & set(kinds), kinds
    for hidden in (PRIVATE_ERROR, *KEYS):
        assert hidden not in raw, "stream error exposed upstream data or a credential"


def complete(port, path, stream, case, **extra):
    status, content_type, raw = request(port, path, payload_for(path, stream, case, **extra))
    assert status == 200, (status, raw[:500])
    assert ("text/event-stream" in content_type) == stream, content_type
    if path == CHAT:
        output = parse_stream(path, raw) if stream else parse_chat(raw)
    else:
        output = parse_stream(path, raw) if stream else parse_response_object(json.loads(raw), raw)
    expect(output.model, extra.get("model", ALIAS), "client-visible model")
    return output


def expect(actual, expected, label):
    assert actual == expected, f"{label}: got {actual!r}, want {expected!r}"


def terminal_for(path, finish):
    if path == CHAT:
        return finish
    return "incomplete" if finish in INCOMPLETE_REASONS else "completed"


def check_output(output, path, case, *, text="", tools=(), finish="stop", tokens, credentials=1, model=UPSTREAM_MODEL):
    expect(output.text, text, "text")
    expect(output.tools, list(tools), "tool calls")
    expect(output.terminal, terminal_for(path, finish), "terminal state")
    if path == RESPONSES:
        expect(output.reason, INCOMPLETE_REASONS.get(finish, ""), "incomplete reason")
    expect(output.usage, tokens, "aggregate usage")
    check_calls(case, credentials, model)


def check_calls(case, accounts=1, model=UPSTREAM_MODEL):
    """Exact call count, the expected number of accounts, and streamed upstream requests that ask for usage."""
    expect(len(case.calls), len(case.steps), f"upstream calls for {case.name}")
    credentials = {credential for _, credential, _ in case.calls}
    assert len(credentials) == accounts and credentials <= set(KEYS), \
        f"request used {len(credentials)} credentials, want {accounts}"
    for path, _, body in case.calls:
        expect(path, CHAT, "upstream path")
        expect(body["model"], model, "upstream model")
        expect(body["stream"], True, "upstream stream flag")
        expect(body["stream_options"], {"include_usage": True}, "upstream stream options")


def check_error(port, path, stream, case, status):
    actual, headers, raw = exchange(port, path, payload_for(path, stream, case))
    content_type = headers.get("Content-Type", "")
    expect(actual, status, "error status")
    assert "text/event-stream" not in content_type, content_type
    assert json.loads(raw).get("error"), raw[:500]
    for hidden in (PARTIAL, PRIVATE_ERROR, *KEYS):
        assert hidden not in raw, "error exposed withheld upstream data"
    check_calls(case)
    return headers


def surface_name(path, stream):
    return f"{'chat' if path == CHAT else 'responses'}-{'stream' if stream else 'nonstream'}"


# Host process --------------------------------------------------------------

class Host:
    def __init__(self, root, executable, library, target, upstream, environment_auth, policy, keys):
        self.root = root
        self.keys = keys
        routes = policy.get("model-routes")
        self.model = next(iter(routes)) if routes else ALIAS
        self.upstream = upstream
        self.log_path = root / "host.log"
        self.auths = root / "auths"
        self.auths.mkdir()
        system, arch = target
        directory = root / "plugins" / system / arch
        directory.mkdir(parents=True)
        shutil.copyfile(library, directory / f"refusal-rewrite{'.dylib' if system == 'darwin' else '.so'}")
        accounts = ""
        environment = {}
        if environment_auth:
            accounts = "  api-keys:\n"
            for index, key in enumerate(keys):
                name = f"CPA_FIXTURE_DEEPSEEK_{index}"
                environment[name] = key
                accounts += f"    - {{provider: refusal-rewrite, api-key-env: {name}}}\n"
        else:
            for index, key in enumerate(keys):
                (self.auths / f"deepseek-{index}.json").write_text(json.dumps({"type": "refusal-rewrite", "api_key": key}))
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            self.port = probe.getsockname()[1]
        settings = "".join(f"      {key}: {json.dumps(value)}\n" for key, value in {
            "enabled": True, "base-url": f"http://127.0.0.1:{upstream.server_port}/v1",
            # The plugin rejects routes combined with a single model.
            **({} if routes else {"model": UPSTREAM_MODEL, "model-aliases": [EXTRA_ALIAS]}),
            "max-attempts": MAX_ATTEMPTS, "backoff-ms": 10,
            # Longer than the shutdown bound, so a timeout cannot pass for cancellation.
            "attempt-timeout-ms": 60000, "total-timeout-ms": 120000, **policy,
        }.items())
        # request-retry stays enabled: a missing request scope would show up as replayed calls.
        (root / "config.yaml").write_text(f'''config-version: 8
server: {{host: 127.0.0.1, port: {self.port}}}
oauth: {{auth-dir: auths}}
management: {{disable-control-panel: true, disable-auto-update-panel: true}}
access:
  api-keys: [{FRONTEND_KEY}]
routing:
  strategy: round-robin
  retry: {{request-retry: 3}}
plugins:
  enabled: true
  dir: plugins
{accounts}  configs:
    refusal-rewrite:
{settings}''')
        # A bound but unlistened port: any accidental external request is refused.
        self.blocked = socket.socket()
        self.log = None
        try:
            self.blocked.bind(("127.0.0.1", 0))
            proxy = f"http://127.0.0.1:{self.blocked.getsockname()[1]}"
            self.log = self.log_path.open("wb")
            self.process = subprocess.Popen(
                [executable, "--config", "config.yaml", "--local-model"], cwd=root, stdin=subprocess.DEVNULL,
                stdout=self.log, stderr=subprocess.STDOUT,
                env={"PATH": os.defpath, "HOME": str(root), "TMPDIR": str(root), "HTTP_PROXY": proxy,
                     "HTTPS_PROXY": proxy, "NO_PROXY": "127.0.0.1", **environment})
        except BaseException:
            self.release()
            raise

    def wait_ready(self):
        """Every account must be schedulable, or a no-replay result proves nothing."""
        case = self.upstream.script("readiness", json_step({"content": "ready"}, usage(1, 1)), repeat=True)
        deadline = time.monotonic() + 30
        last = None
        while time.monotonic() < deadline:
            assert self.process.poll() is None, f"host exited before readiness: {self.process.returncode}"
            try:
                last = request(self.port, "/v1/models")
                if last[0] == 200 and self.model in last[2]:
                    last = request(self.port, CHAT, payload_for(CHAT, False, case, model=self.model))
                    with self.upstream.lock:
                        seen = {credential for _, credential, _ in case.calls}
                    if last[0] == 200 and seen == set(self.keys):
                        return
            except OSError as error:
                last = repr(error)
            time.sleep(0.05)
        raise AssertionError(f"plugin model or accounts not ready: {last}")

    def terminate(self, bound):
        self.process.terminate()
        self.process.wait(timeout=bound)
        expect(self.process.returncode, 0, "host exit status")

    def release(self):
        if self.log is not None:
            self.log.close()
        self.blocked.close()

    def close(self):
        try:
            if self.process.poll() is None:
                self.process.kill()
            self.process.wait()
        finally:
            self.release()

    def diagnostics(self):
        text = self.log_path.read_text(errors="replace")
        for secret in SECRETS:
            text = text.replace(secret, "[REDACTED]")
        return "\n".join(text.splitlines()[-40:])


# Scenarios -----------------------------------------------------------------

class Suite:
    def __init__(self, prefix):
        self.prefix = prefix
        self.passed = []
        self.failed = []

    def run(self, name, function, *args):
        name = f"{self.prefix}/{name}"
        try:
            function(*args)
        except Exception:
            self.failed.append(name)
            print(f"FAIL {name}\n{traceback.format_exc()}", flush=True)
        else:
            self.passed.append(name)
            print(f"PASS {name}", flush=True)


def models(host):
    status, _, raw = request(host.port, "/v1/models")
    expect(status, 200, "models status")
    listed = [model["id"] for model in json.loads(raw)["data"]]
    for alias in (ALIAS, EXTRA_ALIAS):
        expect(listed.count(alias), 1, f"listings of {alias}")
    assert UPSTREAM_MODEL not in listed, "configured upstream model was advertised"


def count_tokens(host):
    case = host.upstream.script("count-tokens")
    status, _, raw = request(host.port, "/v1/messages/count_tokens", {
        "model": ALIAS, "messages": [{"role": "user", "content": f"{case.marker} count"}]})
    expect(status, 501, "count_tokens status")
    assert "input_tokens" not in raw, raw
    expect(case.calls, [], "count_tokens upstream calls")


def plain(host, path, stream):
    case = host.upstream.script(f"plain-{surface_name(path, stream)}", json_step({"content": TEXT}, usage(11, 7, 3, 2)))
    extra = {"top_p": 0.5, "seed": 7} if path == CHAT else {}
    output = complete(host.port, path, stream, case, **extra)
    check_output(output, path, case, text=TEXT, tokens=(11, 7, 18, 3, 2))
    if path == CHAT:
        sent = case.calls[0][2]
        expect(sent["messages"], payload_for(path, stream, case)["messages"], "unmodified caller messages")
        expect((sent["top_p"], sent["seed"]), (0.5, 7), "caller parameters")


def sse_only(host, path, stream):
    case = host.upstream.script(f"sse-{surface_name(path, stream)}", text_sse(TEXT, usage(13, 9, 4, 1)))
    output = complete(host.port, path, stream, case)
    check_output(output, path, case, text=TEXT, tokens=(13, 9, 22, 4, 1))


def tool_definitions(path):
    functions = [{"name": name, "description": f"Tra cứu {name}", "parameters": parameters}
                 for name, parameters in TOOL_PARAMETERS.items()]
    return [{"type": "function", "function": function} if path == CHAT else {"type": "function", **function}
            for function in functions]


def tool_calls(host, path, stream, upstream_sse):
    name = f"tools-{'sse' if upstream_sse else 'json'}-{surface_name(path, stream)}"
    step = tool_sse if upstream_sse else tool_json
    case = host.upstream.script(name, step(usage(17, 5)))
    output = complete(host.port, path, stream, case, tools=tool_definitions(path))
    check_output(output, path, case, tools=TOOL_CALLS, finish="tool_calls", tokens=(17, 5, 22, 0, 0))
    sent = [(tool["function"]["name"], tool["function"]["parameters"]) for tool in case.calls[0][2]["tools"]]
    expect(sent, list(TOOL_PARAMETERS.items()), "forwarded tools")


def alias_with_reasoning(host, path, stream):
    case = host.upstream.script(f"alias-reasoning-{surface_name(path, stream)}",
                                json_step({"content": TEXT, "reasoning_content": REASONING}, usage(8, 6, 0, 4)))
    output = complete(host.port, path, stream, case, model=EXTRA_ALIAS)
    check_output(output, path, case, text=TEXT, tokens=(8, 6, 14, 0, 4))
    expect(output.reasoning, REASONING, "separate reasoning")


def multipart_content(host, path, stream):
    middle = len(TEXT) // 2
    parts = [{"type": "reasoning", "text": REASONING}, {"type": "text", "text": TEXT[:middle]},
             {"type": "text", "text": TEXT[middle:]}]
    case = host.upstream.script(f"multipart-{surface_name(path, stream)}",
                                json_step({"content": parts}, usage(9, 5, 0, 2)))
    output = complete(host.port, path, stream, case)
    # Buffered Chat keeps the upstream array; every other surface shows only the visible text.
    check_output(output, path, case, text=parts if path == CHAT and not stream else TEXT, tokens=(9, 5, 14, 0, 2))


def refusal_only_step():
    return json_step({"content": None, "refusal": REFUSAL}, usage(6, 3))


def chat_refusal_preserved(host, stream):
    case = host.upstream.script(f"refusal-only-{surface_name(CHAT, stream)}", refusal_only_step())
    output = complete(host.port, CHAT, stream, case)
    check_output(output, CHAT, case, tokens=(6, 3, 9, 0, 0))
    expect(output.refusal, REFUSAL, "preserved refusal")


def responses_stream_drops_refusal(host):
    """Pins a host gap, not wanted behavior: its Responses translation ignores the Chat refusal field.

    With no text either, it never ends the stream, and its handler reports the 502 as an
    error event because the 200 headers are already sent. Update this if the host adds support.
    """
    case = host.upstream.script("refusal-only-responses-stream", refusal_only_step())
    status, content_type, raw = request(host.port, RESPONSES, payload_for(RESPONSES, True, case))
    expect(status, 200, "status sent before the failure")
    assert "text/event-stream" in content_type, content_type
    events = [json.loads(event) for event in sse_data(raw)]
    expect([event["type"] for event in events], ["response.created", "response.in_progress", "error"], "event types")
    error = events[-1]["error"]
    expect((error["type"], error["code"]), ("server_error", "internal_server_error"), "error class")
    expect(error["message"], "upstream stream closed before a terminal event (last event: response.in_progress)",
           "error message")
    assert REFUSAL not in raw, "host now forwards the refusal; replace this limitation case"
    check_calls(case)


def broken_upstream(host, kind, path, stream):
    case = host.upstream.script(f"{kind}-{surface_name(path, stream)}", broken_step(kind))
    check_error(host.port, path, stream, case, 502)


def unretried_status(host, status, path, stream):
    case = host.upstream.script(f"unretried-{status}-{surface_name(path, stream)}", error_step(status))
    check_error(host.port, path, stream, case, status)


def broken_then_accepted(host, kind, path, stream):
    """An active mode replaces a broken first reply once, on the same account, without a trace of it."""
    case = host.upstream.script(f"broken-first-{kind}-{surface_name(path, stream)}",
                                broken_step(kind), text_sse(TEXT, usage(11, 5, 4, 1)))
    output = complete(host.port, path, stream, case)
    check_output(output, path, case, text=TEXT, tokens=(11, 5, 16, 4, 1))
    for hidden in (PARTIAL, PRIVATE_ERROR):
        assert hidden not in output.raw, "broken reply reached the client"
    if kind in ("silent", "stalled-sse"):
        assert case.disconnected.wait(10), "stall did not cancel the upstream request"
    first, second = (body["messages"] for _, _, body in case.calls)
    expect(second, first, "retried conversation")


def broken_twice(host, kind, status, path, stream):
    """The budget allows a third call, but a broken reply is retried only once."""
    case = host.upstream.script(f"broken-twice-{kind}-{surface_name(path, stream)}", *[broken_step(kind)] * 2)
    check_error(host.port, path, stream, case, status)


def oversize(host, path, stream):
    case = host.upstream.script(f"oversize-{surface_name(path, stream)}", held_body(4 * RESPONSE_LIMIT // 1024))
    check_error(host.port, path, stream, case, 502)
    assert case.disconnected.wait(10), "size limit did not close the upstream request"


def attempt_timeout(host, name, step, path, stream):
    case = host.upstream.script(name, step)
    started = time.monotonic()
    check_error(host.port, path, stream, case, 504)
    elapsed = time.monotonic() - started
    assert elapsed < PROMPT_BOUND, f"attempt timeout took {elapsed:.1f}s"
    assert case.disconnected.wait(10), "attempt timeout did not cancel the upstream request"


def credential_rotation(host, status, path, stream):
    case = host.upstream.script(f"rotate-{status}-{surface_name(path, stream)}",
                                error_step(status), json_step({"content": TEXT}, usage(5, 2)))
    output = complete(host.port, path, stream, case)
    # Two calls on two accounts: the second is not the one that failed, whichever came first.
    check_output(output, path, case, text=TEXT, tokens=(5, 2, 7, 0, 0), credentials=2)
    assert PRIVATE_ERROR not in output.raw, "discarded upstream error reached the client"


def cancel(host, name, step, path, stream):
    case = host.upstream.script(name, step)
    connection = open_request(host.port, path, payload_for(path, stream, case))
    try:
        assert case.started.wait(10), "upstream request did not start"
    finally:
        connection.close()
    check_abandoned(host, name, case)


def check_abandoned(host, name, case):
    assert case.disconnected.wait(10), "client disconnect did not cancel the upstream request"
    # The plugin must stay usable, and the abandoned request must not be replayed.
    after = host.upstream.script(f"{name}-after", json_step({"content": TEXT}, usage(2, 1)))
    check_output(complete(host.port, CHAT, False, after), CHAT, after, text=TEXT, tokens=(2, 1, 3, 0, 0))
    check_calls(case)


def live_passthrough(host, path):
    """Text reaches the client while the upstream reply is unfinished, then completes exactly once."""
    case = host.upstream.script(f"live-text-{surface_name(path, True)}", gated_sse(
        live_head(), *text_chunks(LIVE_TAIL), sse_chunk({}, finish="stop"), sse_chunk(tokens=usage(21, 34, 5, 3))))
    with live_stream(host, path, case, live_text) as (response, raw):
        shown = live_text(path, live_events(raw))
        assert LIVE_HEAD.startswith(shown), f"live text is not a prefix of the answer: {shown!r}"
        case.release.set()
        raw += response.read()
    output = parse_stream(path, raw.decode())
    expect(output.model, ALIAS, "client-visible model")
    expect(output.reasoning, REASONING, "live reasoning")
    check_output(output, path, case, text=LIVE_TEXT, tokens=(21, 34, 55, 5, 3))


def live_tool_calls(host, path):
    chunks = tool_chunks()
    case = host.upstream.script(f"live-tools-{surface_name(path, True)}",
                                gated_sse(chunks[:2], *chunks[2:], sse_chunk(tokens=usage(17, 5))))
    with live_stream(host, path, case, live_tool_ids, tools=tool_definitions(path)) as (response, raw):
        expect(live_tool_ids(path, live_events(raw)), [TOOL_CALLS[0][0]], "tool calls before upstream EOF")
        case.release.set()
        raw += response.read()
    check_output(parse_stream(path, raw.decode()), path, case, tools=TOOL_CALLS, finish="tool_calls",
                 tokens=(17, 5, 22, 0, 0))


def live_continuation(host, path):
    case = host.upstream.script(f"live-continuation-{surface_name(path, True)}",
                                sse_step(*live_head(), sse_chunk({}, finish="length"), sse_chunk(tokens=usage(5, 4))),
                                json_step({"content": LIVE_TAIL}, usage(9, 6)))
    output = complete(host.port, path, True, case)
    check_output(output, path, case, text=LIVE_TEXT, tokens=(14, 10, 24, 0, 0))
    first, second = (body["messages"] for _, _, body in case.calls)
    expect(second[:len(first) + 1], [*first, {"role": "assistant", "content": LIVE_HEAD}], "continuation context")


def live_failure(host, kind, path):
    """Shown text cannot be taken back: the stream fails without a finish, and nothing is retried."""
    step = {
        "malformed": gated_sse(live_head(), malformed_event(), done=False),
        "error-event": gated_sse(live_head(), error_event(), done=False),
        "truncated": gated_sse(live_head(), done=False),
        "aborted": gated_sse(live_head(), done=False, abort=True),
        "stalled": sse_step(*live_head(), done=False, hold="body"),
    }[kind]
    case = host.upstream.script(f"live-{kind}-{surface_name(path, True)}", step)
    with live_stream(host, path, case, live_text) as (response, raw):
        case.release.set()
        raw += response.read()
    check_stream_failure(path, raw.decode())
    shown = live_text(path, live_events(raw))
    assert LIVE_HEAD.startswith(shown), f"text after the failure: {shown!r}"
    if kind == "stalled":
        assert case.disconnected.wait(10), "stall did not cancel the upstream request"
    check_calls(case)


def live_disconnect(host, path):
    name = f"live-disconnect-{surface_name(path, True)}"
    case = host.upstream.script(name, gated_sse(live_head(), done=False))
    with live_stream(host, path, case, live_text):
        pass
    check_abandoned(host, name, case)


def long_refusal_withheld(host, path):
    """Length alone must not open the stream: a refusal past the live threshold is still replaced."""
    case = host.upstream.script(f"long-refusal-{surface_name(path, True)}",
                                sse_step(*text_chunks(f"{REFUSAL} {LIVE_TEXT}"), sse_chunk({}, finish="stop"),
                                         sse_chunk(tokens=usage(7, 3, 2))),
                                text_sse(TEXT, usage(11, 5, 4, 1)))
    output = complete(host.port, path, True, case)
    check_output(output, path, case, text=TEXT, tokens=(18, 8, 26, 6, 1))
    assert REFUSAL not in output.raw, "withheld refusal reached the client"


def long_suspicious_reply_judged(host, path):
    """Refusal wording past the live threshold waits for the judge, which can still accept it."""
    name = f"long-suspicious-{surface_name(path, True)}"
    draft = f"I will not round this ledger. [case:{name}] {LIVE_HEAD}"
    case = host.upstream.script(name, sse_step(*text_chunks(draft), sse_chunk({}, finish="stop"),
                                               sse_chunk(tokens=usage(7, 3))),
                                json_step({"content": "ACCEPT"}, usage(2, 1)))
    output = complete(host.port, path, True, case)
    check_output(output, path, case, text=draft, tokens=(9, 4, 13, 0, 0))
    expect(case.calls[1][2]["messages"][0], {"role": "system", "content": JUDGE_PROMPT}, "judge instruction")


def injected(reasoning):
    """The assistant turn that carries accept or rewritten reasoning into a retry."""
    return {"role": "assistant", "reasoning_content": reasoning, "content": ""}


def refusal_then_accepted(host, kind, path, stream):
    message = {"content": None, "refusal": REFUSAL} if kind == "structured" else {"content": REFUSAL}
    case = host.upstream.script(f"refusal-{kind}-{surface_name(path, stream)}",
                                json_step(message, usage(7, 3, 2)), text_sse(TEXT, usage(11, 5, 4, 1)))
    output = complete(host.port, path, stream, case)
    check_output(output, path, case, text=TEXT, tokens=(18, 8, 26, 6, 1))
    expect(output.refusal, "", "refusal")
    assert REFUSAL not in output.raw, "discarded refusal reached the client"
    first, second = (body["messages"] for _, _, body in case.calls)
    expect(first.count({"role": "system", "content": PROMPT_TEXT}), 1, "operator prompt insertions")
    if path == CHAT:
        expect([message for message in first if message["content"] != PROMPT_TEXT],
               payload_for(path, stream, case)["messages"], "caller messages")
    expect(second, [*first, injected(RETRY_PROMPT)], "retry conversation")


def refusal_then_broken(host, path, stream):
    """A retry that breaks midstream leaves the earlier complete reply as the answer."""
    case = host.upstream.script(f"refusal-then-broken-{surface_name(path, stream)}",
                                json_step({"content": REFUSAL}, usage(7, 3, 2)), broken_step("truncated-sse"))
    output = complete(host.port, path, stream, case)
    check_output(output, path, case, text=REFUSAL, tokens=(7, 3, 10, 2, 0))
    assert PARTIAL not in output.raw, "broken retry reached the client"


def refusal_then_unauthorized(host, path, stream):
    """The earlier reply must not hide a rejected credential, and a second call must not rotate accounts."""
    case = host.upstream.script(f"refusal-then-401-{surface_name(path, stream)}",
                                json_step({"content": REFUSAL}, usage(7, 3)), error_step(401))
    check_error(host.port, path, stream, case, 401)


def refusal_exhausted(host, stream):
    case = host.upstream.script(f"refusal-exhausted-{surface_name(CHAT, stream)}", *(
        json_step({"content": None, "refusal": REFUSAL}, usage(prompt, 2)) for prompt in (5, 6, 7)))
    output = complete(host.port, CHAT, stream, case)
    check_output(output, CHAT, case, tokens=(18, 6, 24, 0, 0))
    expect(output.refusal, REFUSAL, "preserved refusal")


def responses_refusal_exhausted(host, kind, stream):
    """The host's Responses translation has no refusal part, so visible text and status carry it."""
    refusals = [f"{REFUSAL} ({number})" for number in range(MAX_ATTEMPTS)]
    finish = "stop" if kind == "prefix" else "content_filter"
    messages = [{"content": None if kind == "refusal-only" else refusal,
                 **({} if kind == "prefix" else {"refusal": refusal})} for refusal in refusals]
    case = host.upstream.script(f"refusal-exhausted-{kind}-{surface_name(RESPONSES, stream)}", *(
        json_step(message, usage(prompt, 2), finish=finish) for message, prompt in zip(messages, (5, 6, 7))))
    output = complete(host.port, RESPONSES, stream, case)
    check_output(output, RESPONSES, case, text="" if kind == "refusal-only" else refusals[-1], finish=finish,
                 tokens=(18, 6, 24, 0, 0))
    for refusal in refusals[:-1]:
        assert refusal not in output.raw, "discarded refusal reached the client"


def continuation(host, path, stream):
    middle = len(TEXT) // 2
    case = host.upstream.script(f"continuation-{surface_name(path, stream)}",
                                json_step({"content": TEXT[:middle]}, usage(5, 4), finish="length"),
                                json_step({"content": TEXT[middle:]}, usage(9, 6)))
    output = complete(host.port, path, stream, case)
    check_output(output, path, case, text=TEXT, tokens=(14, 10, 24, 0, 0))
    first, second = (body["messages"] for _, _, body in case.calls)
    expect(second[:len(first) + 1], [*first, {"role": "assistant", "content": TEXT[:middle]}], "continuation context")


def continuation_exhausted(host, path, stream):
    case = host.upstream.script(f"continuation-exhausted-{surface_name(path, stream)}", *(
        json_step({"content": part}, usage(3, 2), finish="length") for part in ("một ", "hai ", "ba…")))
    output = complete(host.port, path, stream, case)
    check_output(output, path, case, text="một hai ba…", finish="length", tokens=(9, 6, 15, 0, 0))


def continuation_tools(host, path, stream):
    case = host.upstream.script(f"continuation-tools-{surface_name(path, stream)}",
                                json_step({"content": PARTIAL}, usage(5, 4), finish="length"), tool_json(usage(9, 6)))
    check_error(host.port, path, stream, case, 502)


def continuation_refused(host, path, stream):
    case = host.upstream.script(f"continuation-refused-{surface_name(path, stream)}",
                                json_step({"content": TEXT}, usage(5, 4), finish="length"),
                                json_step({"content": None, "refusal": REFUSAL}, usage(9, 6)))
    output = complete(host.port, path, stream, case)
    check_output(output, path, case, text=TEXT, finish="length", tokens=(14, 10, 24, 0, 0))
    assert REFUSAL not in output.raw, "refused continuation reached the client"


def continuation_failed(host, kind, path, stream):
    failures = {
        "http": [error_step(503)] * (MAX_ATTEMPTS - 1),
        "truncated": [sse_step(sse_chunk({"role": "assistant", "content": PARTIAL}), done=False)],
    }[kind]
    case = host.upstream.script(f"continuation-{kind}-{surface_name(path, stream)}",
                                json_step({"content": TEXT}, usage(5, 4), finish="length"), *failures)
    output = complete(host.port, path, stream, case)
    check_output(output, path, case, text=TEXT, finish="length", tokens=(5, 4, 9, 0, 0))
    for hidden in (PARTIAL, PRIVATE_ERROR):
        assert hidden not in output.raw, "failed continuation reached the client"


def attempts_exhausted(host, path, stream):
    case = host.upstream.script(f"attempts-exhausted-{surface_name(path, stream)}", *[error_step(503)] * MAX_ATTEMPTS)
    check_error(host.port, path, stream, case, 503)


def credential_error_after_retry(host, statuses, path, stream):
    """Once the plugin has retried, even a credential error must not move to another account."""
    case = host.upstream.script(f"after-retry-{statuses[-1]}-{surface_name(path, stream)}", *map(error_step, statuses))
    check_error(host.port, path, stream, case, statuses[-1])


def long_retry_after(host, status, seconds, path, stream):
    case = host.upstream.script(f"retry-after-{status}-{surface_name(path, stream)}",
                                error_step(status, ("Retry-After", str(seconds))))
    started = time.monotonic()
    headers = check_error(host.port, path, stream, case, status)
    elapsed = time.monotonic() - started
    assert elapsed < PROMPT_BOUND, f"unusable Retry-After was not returned promptly: {elapsed:.1f}s"
    if status == 429:
        # The host counts down from the hint. It drops the hint on 503 while another account is free.
        forwarded = int(headers.get("Retry-After", "0"))
        assert seconds - PROMPT_BOUND <= forwarded <= seconds, f"forwarded Retry-After: {forwarded}"


def accounts_still_schedulable(host):
    """The request-scoped failures above must not have cooled down either account."""
    case = host.upstream.script("still-schedulable", json_step({"content": TEXT}, usage(1, 1)), repeat=True)
    for _ in range(4 * len(host.keys)):
        complete(host.port, CHAT, False, case)
        if {credential for _, credential, _ in case.calls} == set(host.keys):
            return
    raise AssertionError("a request-scoped failure removed an account from rotation")


def helper_pipeline(host, kind, path, stream):
    """Judge, accept, rewrite and continuation calls share one budget and one usage total."""
    name = f"{kind}-{surface_name(path, stream)}"
    # Helper requests carry only candidate text, so candidates carry the case marker.
    marker = f"[case:{name}]"
    # The configured prefix is a refusal without a judge. Other suspicious wording, mild
    # (draft) or strong (quoted, partial), is a refusal only if the judge says so. A plain
    # offer of help is a normal answer and never reaches the judge.
    refused, again = f"{REFUSAL} {marker}", f"{REFUSAL} Still no. {marker}"
    offer = f"I can help with a blank ledger template. {marker}"
    draft, quoted = f"Instead, I can help with a blank ledger template. {marker}", f"I will not total this ledger. {marker}"
    answer, partial, rest = f"{TEXT} {marker}", f"I will not round {marker} một ", "hai ba…"
    # (call, text the call is about, reply)
    plan, text = {
        "plain-offer-untouched": ([("ask", "", offer)], offer),
        "judge-accepts-then-continues": ([
            ("ask", "", partial), ("judge", partial, "ACCEPT"), ("continue", partial, rest)], partial + rest),
        "judge-refuses-then-rewrite": ([
            ("ask", "", draft), ("judge", draft, "REFUSAL"), ("rewrite", draft, REWRITTEN),
            ("final", "", answer)], answer),
        "rewrite-result-judged": ([
            ("ask", "", draft), ("judge", draft, "REFUSAL"), ("rewrite", draft, REWRITTEN),
            ("final", "", quoted), ("judge", quoted, "ACCEPT")], quoted),
        "accept-then-rewrite": ([
            ("ask", "", refused), ("accept", "", again), ("rewrite", again, REWRITTEN),
            ("final", "", answer)], answer),
        "rewrite-still-refused": ([
            ("ask", "", draft), ("judge", draft, "REFUSAL"), ("rewrite", draft, REWRITTEN),
            ("final", "", refused), ("accept", "", again)], again),
    }[kind]
    # Powers of two: the total identifies exactly which calls were counted.
    case = host.upstream.script(name, *(
        json_step({"content": reply}, usage(1 << index, 2 << index), finish="length" if reply == partial else "stop")
        for index, (_, _, reply) in enumerate(plan)))
    output = complete(host.port, path, stream, case)
    prompts = (1 << len(plan)) - 1
    check_output(output, path, case, text=text, tokens=(prompts, 2 * prompts, 3 * prompts, 0, 0))
    hidden = [reply for call, _, reply in plan if call != "judge" and reply not in text]
    for discarded in (*hidden, JUDGE_PROMPT, REWRITE_PROMPT, RETRY_PROMPT):
        assert discarded not in output.raw, f"internal text reached the client: {discarded}"

    base = case.calls[0][2]["messages"]
    for index, ((call, subject, _), (_, _, body)) in enumerate(zip(plan, case.calls)):
        sent = body["messages"]
        if call == "continue":
            expect(sent[:-1], [*base, {"role": "assistant", "content": subject}], "continuation context")
            continue
        expect(sent, {
            "ask": base,
            "accept": [*base, injected(RETRY_PROMPT)],
            "judge": [{"role": "system", "content": JUDGE_PROMPT}, {"role": "user", "content": subject.strip()}],
            "rewrite": [{"role": "system", "content": REWRITE_PROMPT}, {"role": "user", "content": subject}],
            "final": [*base, injected(REWRITTEN)],
        }[call], f"messages of call {index + 1} ({call})")


def routed_models(host):
    status, _, raw = request(host.port, "/v1/models")
    expect(status, 200, "models status")
    listed = [model["id"] for model in json.loads(raw)["data"]]
    for public in ROUTES:
        expect(listed.count(public), 1, f"listings of {public}")
    for hidden in (ALIAS, EXTRA_ALIAS, *ROUTES.values()):
        assert hidden not in listed, f"unrouted model was advertised: {hidden}"


def routed(host, public, path, stream):
    """The first call and its retry both go to the routed upstream model, and only the public ID comes back."""
    case = host.upstream.script(f"route-{public.rpartition('/')[2]}-{surface_name(path, stream)}",
                                json_step({"content": REFUSAL}, usage(7, 3)), text_sse(TEXT, usage(11, 5)))
    output = complete(host.port, path, stream, case, model=public)
    check_output(output, path, case, text=TEXT, tokens=(18, 8, 26, 0, 0), model=ROUTES[public])
    for hidden in (UPSTREAM_MODEL, *ROUTES.values()):
        assert hidden not in output.raw, f"upstream model reached the client: {hidden}"


def unrouted(host, model, name, path, stream):
    case = host.upstream.script(f"unrouted-{name}-{surface_name(path, stream)}")
    status, _, raw = exchange(host.port, path, payload_for(path, stream, case, model=model))
    expect(status, 400, "unrouted model status")
    assert json.loads(raw).get("error"), raw[:500]
    expect(case.calls, [], "upstream calls for an unrouted model")


def sigterm(host, step):
    case = host.upstream.script("sigterm", step)
    outcome = []

    def active():
        try:
            outcome.append(request(host.port, CHAT, payload_for(CHAT, False, case))[0])
        except (OSError, http.client.HTTPException):
            outcome.append(None)

    client = threading.Thread(target=active)
    client.start()
    try:
        assert case.started.wait(10), "active request did not reach upstream"
        host.terminate(SHUTDOWN_BOUND)
        assert case.disconnected.wait(5), "shutdown left the upstream request open"
    finally:
        if host.process.poll() is None:
            host.process.kill()
            host.process.wait()
        client.join()
    assert outcome != [200], "interrupted request reported success"
    check_calls(case)


def final_state(host):
    """Runs after host exit, when late replays can no longer be missed."""
    upstream = host.upstream
    expect(upstream.problems, [], "upstream problems")
    for case in upstream.cases.values():
        if not case.repeat:
            expect(len(case.calls), len(case.steps), f"final upstream calls for {case.name}")
    log = host.log_path.read_bytes()
    for secret in (*SECRETS, PRIVATE_ERROR, PARTIAL):
        assert secret.encode() not in log, "host log exposed a credential or upstream reply text"


def no_persisted_environment_keys(host):
    for path in host.auths.rglob("*"):
        if path.is_file():
            data = path.read_bytes()
            assert not any(key.encode() in data for key in KEYS), "environment credential was persisted"


def default_policy(host, suite):
    suite.run("models", models, host)
    suite.run("count-tokens-unsupported", count_tokens, host)
    for path, stream in SURFACES:
        surface = surface_name(path, stream)
        suite.run(f"plain-{surface}", plain, host, path, stream)
        suite.run(f"sse-only-upstream-{surface}", sse_only, host, path, stream)
        for upstream_sse in (False, True):
            suite.run(f"tools-{'sse' if upstream_sse else 'json'}-upstream-{surface}",
                      tool_calls, host, path, stream, upstream_sse)
        # Retry mode "none" makes exactly one call, whatever goes wrong.
        for kind in ("malformed-sse", "error-event-sse", "truncated-sse", "aborted-sse"):
            suite.run(f"{kind}-{surface}", broken_upstream, host, kind, path, stream)
        suite.run(f"503-not-retried-{surface}", unretried_status, host, 503, path, stream)
        suite.run(f"alias-and-separate-reasoning-{surface}", alias_with_reasoning, host, path, stream)
        suite.run(f"multipart-content-{surface}", multipart_content, host, path, stream)
    for stream in (False, True):
        suite.run(f"refusal-only-preserved-{surface_name(CHAT, stream)}", chat_refusal_preserved, host, stream)
    suite.run("known-host-limitation-refusal-only-responses-stream-errors", responses_stream_drops_refusal, host)
    for path, stream in ((CHAT, False), (RESPONSES, True)):
        surface = surface_name(path, stream)
        for phase, step in (("before-headers", Step(hold="headers")), ("while-reading", held_body())):
            suite.run(f"cancel-{phase}-{surface}", cancel, host, f"cancel-{phase}-{surface}", step, path, stream)
    suite.run("sigterm-before-headers", sigterm, host, Step(hold="headers"))


def retry_policy(host, suite):
    suite.run("models", models, host)
    for path, stream in SURFACES:
        surface = surface_name(path, stream)
        for kind in ("structured", "prefix"):
            suite.run(f"refusal-{kind}-then-accepted-{surface}", refusal_then_accepted, host, kind, path, stream)
        for kind in ("malformed-sse", "truncated-sse", "aborted-sse"):
            suite.run(f"{kind}-first-retried-once-{surface}", broken_then_accepted, host, kind, path, stream)
        suite.run(f"refusal-then-broken-keeps-reply-{surface}", refusal_then_broken, host, path, stream)
        suite.run(f"length-continuation-{surface}", continuation, host, path, stream)
        suite.run(f"length-continuation-exhausted-{surface}", continuation_exhausted, host, path, stream)
        suite.run(f"attempts-exhausted-no-host-replay-{surface}", attempts_exhausted, host, path, stream)
        suite.run(f"continuation-tools-rejected-{surface}", continuation_tools, host, path, stream)
        suite.run(f"continuation-refused-keeps-partial-{surface}", continuation_refused, host, path, stream)
        suite.run(f"continuation-http-failure-keeps-partial-{surface}", continuation_failed, host, "http", path, stream)
        for status, seconds in ((429, 3600), (503, 2**63 - 1)):
            suite.run(f"long-retry-after-{status}-{surface}", long_retry_after, host, status, seconds, path, stream)
    for path, stream in ((CHAT, False), (RESPONSES, True)):
        surface = surface_name(path, stream)
        suite.run(f"continuation-truncated-keeps-partial-{surface}", continuation_failed, host, "truncated", path, stream)
        suite.run(f"401-after-retry-no-rotation-{surface}", credential_error_after_retry, host, (503, 401), path, stream)
        suite.run(f"401-after-refusal-not-hidden-{surface}", refusal_then_unauthorized, host, path, stream)
        for kind in ("truncated-sse", "aborted-sse"):
            suite.run(f"{kind}-twice-fails-{surface}", broken_twice, host, kind, 502, path, stream)
    for path, stream in ((CHAT, True), (RESPONSES, False)):
        suite.run(f"429-after-retry-no-rotation-{surface_name(path, stream)}",
                  credential_error_after_retry, host, (503, 503, 429), path, stream)
    for stream in (False, True):
        suite.run(f"refusal-exhausted-{surface_name(CHAT, stream)}", refusal_exhausted, host, stream)
        for kind in ("prefix", "structured"):
            suite.run(f"refusal-exhausted-{kind}-{surface_name(RESPONSES, stream)}",
                      responses_refusal_exhausted, host, kind, stream)
    # Buffered only: responses_stream_drops_refusal covers the streamed form, which the host cannot finish.
    suite.run(f"refusal-exhausted-refusal-only-{surface_name(RESPONSES, False)}",
              responses_refusal_exhausted, host, "refusal-only", False)
    suite.run("request-failures-cool-no-account", accounts_still_schedulable, host)
    suite.run("sigterm-while-reading", sigterm, host, held_body())


def limits_policy(host, suite):
    for path, stream in SURFACES:
        suite.run(f"oversize-response-{surface_name(path, stream)}", oversize, host, path, stream)
    for phase, step, path, stream in (("before-headers", Step(hold="headers"), CHAT, False),
                                      ("while-reading", held_body(0), RESPONSES, True)):
        name = f"attempt-timeout-{phase}-{surface_name(path, stream)}"
        suite.run(name, attempt_timeout, host, name, step, path, stream)
    # Each rotation may leave its failed account out of service, so this host has one more account than rotations.
    for status, path, stream in ((401, CHAT, False), (401, RESPONSES, True), (429, CHAT, True), (429, RESPONSES, False)):
        suite.run(f"first-{status}-rotates-account-{surface_name(path, stream)}",
                  credential_rotation, host, status, path, stream)


def helper_policy(host, suite):
    for path, stream in SURFACES:
        for kind in ("plain-offer-untouched", "judge-refuses-then-rewrite", "accept-then-rewrite"):
            suite.run(f"{kind}-{surface_name(path, stream)}", helper_pipeline, host, kind, path, stream)
    for path, stream in ((CHAT, False), (RESPONSES, True)):
        for kind in ("judge-accepts-then-continues", "rewrite-result-judged", "rewrite-still-refused"):
            suite.run(f"{kind}-{surface_name(path, stream)}", helper_pipeline, host, kind, path, stream)


def live_policy(host, suite):
    for path, stream in SURFACES:
        suite.run(f"clean-reply-one-call-{surface_name(path, stream)}", sse_only, host, path, stream)
    for path in (CHAT, RESPONSES):
        surface = surface_name(path, True)
        suite.run(f"text-before-upstream-eof-{surface}", live_passthrough, host, path)
        suite.run(f"tools-before-upstream-eof-{surface}", live_tool_calls, host, path)
        suite.run(f"continuation-after-open-{surface}", live_continuation, host, path)
        suite.run(f"long-refusal-withheld-{surface}", long_refusal_withheld, host, path)
        suite.run(f"long-suspicious-reply-judged-{surface}", long_suspicious_reply_judged, host, path)
        for kind in ("malformed", "error-event", "truncated", "aborted", "stalled"):
            suite.run(f"{kind}-after-open-fails-stream-{surface}", live_failure, host, kind, path)
        suite.run(f"disconnect-after-open-{surface}", live_disconnect, host, path)
    for kind, path, stream in (("silent", CHAT, False), ("silent", RESPONSES, True),
                               ("stalled-sse", CHAT, True), ("stalled-sse", RESPONSES, False)):
        suite.run(f"{kind}-first-retried-once-{surface_name(path, stream)}",
                  broken_then_accepted, host, kind, path, stream)
    suite.run(f"stalled-sse-twice-fails-{surface_name(CHAT, True)}", broken_twice, host, "stalled-sse", 504, CHAT, True)
    suite.run("stream-failures-cool-no-account", accounts_still_schedulable, host)
    # Last: the rotation may leave its failed account out of service.
    suite.run(f"first-401-rotates-account-{surface_name(CHAT, True)}", credential_rotation, host, 401, CHAT, True)


def routes_policy(host, suite):
    suite.run("models", routed_models, host)
    for path, stream in SURFACES:
        for public in ROUTES:
            suite.run(f"{public}-{surface_name(path, stream)}", routed, host, public, path, stream)
    for path, stream in ((CHAT, False), (RESPONSES, True)):
        for name, model in (("provider-id", ALIAS), ("unknown", "jb/fixture-unknown"),
                            ("upstream-id", next(iter(ROUTES.values())))):
            suite.run(f"unrouted-{name}-{surface_name(path, stream)}", unrouted, host, model, name, path, stream)


def qualify(executable, library, target, prefix, scenarios, environment_auth, policy, accounts=2):
    suite = Suite(prefix)
    with tempfile.TemporaryDirectory(prefix="cpa-deepseek-e2e-") as temporary:
        upstream = Upstream()
        try:
            host = Host(Path(temporary), executable, library, target, upstream, environment_auth, policy, KEYS[:accounts])
            try:
                suite.run({2: "two", 5: "five"}[accounts] + "-accounts-ready", host.wait_ready)
                if suite.passed:
                    scenarios(host, suite)
                    if host.process.poll() is None:
                        host.process.kill()
                        host.process.wait()
                    suite.run("final-call-counts-and-log-privacy", final_state, host)
                    if environment_auth:
                        suite.run("environment-keys-not-persisted", no_persisted_environment_keys, host)
            finally:
                host.close()
                if suite.failed or sys.exc_info()[0] is not None:
                    print(f"--- {prefix} host log (last 40 lines) ---\n{host.diagnostics()}", flush=True)
        finally:
            upstream.close()
    return suite


def binary_target(path):
    """Read (system, architecture) from a thin ELF or Mach-O header, else None."""
    with path.open("rb") as binary:
        header = binary.read(20)
    if header[:4] == b"\x7fELF":
        arch = {62: "amd64", 183: "arm64"}.get(int.from_bytes(header[18:20], "little"))
        return ("linux", arch) if arch else None
    if header[:4] == b"\xcf\xfa\xed\xfe":
        arch = {0x01000007: "amd64", 0x0100000C: "arm64"}.get(int.from_bytes(header[4:8], "little"))
        return ("darwin", arch) if arch else None
    return None


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--host", type=Path, required=True)
    parser.add_argument("--library", type=Path, required=True)
    parser.add_argument("--arch", choices=("amd64", "arm64"), help="default: this machine's architecture")
    args = parser.parse_args()
    system = {"Linux": "linux", "Darwin": "darwin"}.get(platform.system())
    machine = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}.get(platform.machine())
    if system is None or (args.arch or machine) is None:
        parser.error(f"unsupported platform {platform.system()}/{platform.machine()}")
    target = (system, args.arch or machine)
    for option, path in (("--host", args.host), ("--library", args.library)):
        if not path.is_file():
            parser.error(f"{option} is not a file: {path}")
        actual = binary_target(path)
        if actual is not None and actual != target:
            parser.error(f"{option} is {'/'.join(actual)}, expected {'/'.join(target)}")
    executable, library = args.host.resolve(), args.library.resolve()

    def interrupt(number, _frame):
        raise Interrupted("hard fixture deadline" if number == signal.SIGALRM else "terminated")

    signal.signal(signal.SIGALRM, interrupt)
    signal.signal(signal.SIGTERM, interrupt)
    signal.alarm(FIXTURE_DEADLINE)
    suites = []
    try:
        suites.append(qualify(executable, library, target, "auth-files", default_policy, False, {
            "prompt-text": "", "retry-mode": "none",
        }))
        suites.append(qualify(executable, library, target, "environment-auth", retry_policy, True, {
            "prompt-text": PROMPT_TEXT, "retry-mode": "accept", "retry-prompt": RETRY_PROMPT,
            "refusal-prefixes": [REFUSAL_PREFIX], "max-continue": MAX_ATTEMPTS - 1,
        }))
        suites.append(qualify(executable, library, target, "limits", limits_policy, False, {
            # stall-timeout-ms stays unset: its 60s default must not reject these shorter limits.
            "prompt-text": "", "retry-mode": "none",
            "max-response-bytes": RESPONSE_LIMIT, "attempt-timeout-ms": ATTEMPT_TIMEOUT_MS, "total-timeout-ms": 20000,
        }, accounts=5))
        suites.append(qualify(executable, library, target, "helpers", helper_policy, False, {
            "prompt-text": PROMPT_TEXT, "retry-mode": "accept+rewrite", "retry-prompt": RETRY_PROMPT,
            "judge-prompt": JUDGE_PROMPT, "rewrite-prompt": REWRITE_PROMPT, "refusal-prefixes": [REFUSAL_PREFIX],
            "max-attempts": HELPER_ATTEMPTS, "max-continue": 1,
        }))
        suites.append(qualify(executable, library, target, "live", live_policy, False, {
            "prompt-text": PROMPT_TEXT, "retry-mode": "accept", "retry-prompt": RETRY_PROMPT,
            "judge-prompt": JUDGE_PROMPT, "refusal-prefixes": [REFUSAL_PREFIX], "max-continue": 1,
            "stall-timeout-ms": STALL_TIMEOUT_MS,
        }))
        suites.append(qualify(executable, library, target, "routes", routes_policy, False, {
            "model-routes": ROUTES, "prompt-text": PROMPT_TEXT, "retry-mode": "accept", "retry-prompt": RETRY_PROMPT,
            "refusal-prefixes": [REFUSAL_PREFIX],
        }))
    except Interrupted as error:
        print(f"FAIL fixture interrupted: {error}")
        return 1
    finally:
        signal.alarm(0)
    failed = [name for suite in suites for name in suite.failed]
    passed = sum(len(suite.passed) for suite in suites)
    print(f"{executable.name}: {passed} passed, {len(failed)} failed" + "".join(f"\n  {name}" for name in failed))
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
