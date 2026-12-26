"""How signals get to the server, and what happens if they do not."""

import asyncio
import logging
import threading
import time

import pytest

from sdk import _sender
from sdk.client import ArgusClient, Layer, Severity
from sdk.signal_builder import SignalBuilder
from sdk.tests.fake_argus import FakeArgus

KEY = "argus_sk_do-not-log-me"
L5 = Layer.L5_OUTPUT_DECODING


@pytest.fixture(autouse=True)
def short_waits(monkeypatch):
    monkeypatch.setattr(_sender, "FIRST_WAIT", 0.05)


@pytest.fixture(autouse=True)
def key_is_never_logged(caplog, capfd):
    caplog.set_level(logging.DEBUG)
    yield
    out, err = capfd.readouterr()
    assert KEY not in caplog.text + out + err


def problems(caplog):
    return [r.getMessage() for r in caplog.records if r.name.startswith("sdk") and r.levelno >= logging.WARNING]


def built(category="test.built", app_id="", **context):
    return SignalBuilder.build(5, category, app_id, "1", "1", "test", "i", context=context)


# What is sent


@pytest.mark.asyncio
async def test_sends_what_the_server_expects():
    with FakeArgus() as argus:
        async with ArgusClient(argus.url + "/", app_id="my-app", api_key=KEY) as client:
            assert await client.emit_signal(L5, "a.b", Severity.HIGH, {"output_tokens": 3}, 1.5, "trace")
            assert await client.flush()
    (_, path, headers, [signal]), = argus.requests
    headers = {name.lower(): value for name, value in headers.items()}
    assert path == "/v1/signals"
    assert headers["x-argus-api-key"] == KEY
    assert "authorization" not in headers
    assert headers["content-type"] == "application/json"
    assert signal["source"]["appId"] == "my-app"
    assert (signal["layer"], signal["severity"], signal["traceId"]) == ("L5_OUTPUT_DECODING", "HIGH", "trace")
    assert signal["contextL5"]["outputTokens"] == 3


@pytest.mark.asyncio
async def test_without_app_id_the_server_takes_that_of_the_key():
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            await client.emit_signal(L5, "a")
    assert "appId" not in argus.signals[0]["source"]


@pytest.mark.asyncio
async def test_a_key_from_a_file_can_end_with_a_newline():
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY + "\n") as client:
            await client.emit_signal(L5, "a")
    assert KEY in argus.requests[0][2].values()


@pytest.mark.asyncio
async def test_a_key_that_cannot_be_a_header_is_reported_without_it(caplog):
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY + "\nX: y") as client:
            await client.emit_signal(L5, "a")
    assert any("api_key" in text for text in problems(caplog))
    assert KEY not in str(argus.requests)


@pytest.mark.asyncio
async def test_every_signal_has_a_time_of_its_own():
    """The table keeps one signal for each app, layer and time."""
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            for _ in range(300):
                await client.emit_signal(L5, "a")
            await client.flush()
    assert len({signal["timestamp"] for signal in argus.signals}) == 300


@pytest.mark.asyncio
@pytest.mark.parametrize("layer, context, want", [
    (Layer.L1_HARDWARE, {"cpu_usage_pct": 5.0}, {"cpuUsagePct": 5.0}),
    (Layer.L3_TOKENIZER, {"input_tokens": 5}, {"inputTokens": 5}),
    (Layer.L6_SAFETY, {"category_scores": [{"category": "a", "score": 0.5}]},
     {"categoryScores": [{"category": "a", "score": 0.5}]}),
    (Layer.L7_RAG_RETRIEVAL, {"latency_breakdown": {"search_ms": 2.0}},
     {"operation": "VECTOR_SEARCH", "latencyBreakdown": {"searchMs": 2.0}}),
    (Layer.L8_AGENTS, {"tool_arguments": {"n": 1}, "error": "no"},
     {"operation": "TOOL_CALL", "toolArguments": {"n": "1"}, "toolError": "no"}),
    (Layer.L9_API_GATEWAY, {"status_code": 200}, {"statusCode": 200}),
    (Layer.L10_APPLICATION, {"user_id": "u", "error": "no", "mine": 1},
     {"userId": "u", "errorMessage": "no", "customAttributes": {"mine": "1"}}),
])
async def test_context_has_the_fields_of_the_schema(layer, context, want):
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            assert await client.emit_signal(layer, "a", context=context)
    assert argus.signals[0]["contextL%d" % layer.value] == want


@pytest.mark.asyncio
async def test_context_that_does_not_fit_costs_only_itself(caplog):
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            for _ in range(2):
                assert await client.emit_signal(L5, "a\ud800", context={
                    "output_tokens": "many", "model": "secret prompt", "input_tokens": 2, "finish_reason": "\ud800"})
    assert len(argus.signals) == 2
    assert argus.signals[0]["contextL5"]["inputTokens"] == 2
    text = "".join(problems(caplog))
    assert text.count("output_tokens") == 1 and text.count("model") == 1
    assert "secret prompt" not in text


# What the server answers


@pytest.mark.asyncio
@pytest.mark.parametrize("status", [429, 502, 503, 504])
async def test_temporary_errors_keep_the_signals(status):
    with FakeArgus((status, {"error": "x"}, {}), (status, {"error": "x"}, {})) as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            await client.emit_signal(L5, "a")
            assert await client.flush()
            assert client.get_stats().total_dropped == 0
    assert len(argus.requests) == 3
    assert len({signal["signalId"] for signal in argus.signals}) == 1


@pytest.mark.asyncio
@pytest.mark.parametrize("body, headers", [
    ({}, {"Retry-After": "1"}), ({"error": "ingest queue full", "retry_after": 1}, {})])
async def test_retry_after_is_honoured(body, headers):
    with FakeArgus((429, body, headers)) as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            await client.emit_signal(L5, "a")
            assert await client.flush()
    assert argus.requests[1][0] - argus.requests[0][0] >= 1


def test_waits_grow_and_are_random():
    for failures, low, high in [(1, 0.025, 0.05), (2, 0.05, 0.1), (3, 0.1, 0.2), (500, 30, 60)]:
        waits = {_sender.wait_before_retry(failures, None) for _ in range(50)}
        assert len(waits) > 10
        assert low <= min(waits) and max(waits) <= high
    assert 7 <= _sender.wait_before_retry(1, 7) <= 9
    assert _sender.wait_before_retry(1, 1e300) <= 1.25 * _sender.LONGEST_RETRY_AFTER


def test_retry_after_forms():
    from email.utils import formatdate
    assert _sender.retry_after("5", "") == 5
    assert 25 < _sender.retry_after(formatdate(time.time() + 30, usegmt=True), "") <= 30
    for nonsense in ["-1", "soon", "nan", "inf", ""]:
        assert _sender.retry_after(nonsense, "[") is None


@pytest.mark.asyncio
async def test_connection_errors_keep_the_signals():
    gone = FakeArgus()
    gone.server.server_close()
    async with ArgusClient(gone.url, api_key=KEY) as client:
        assert await client.emit_signal(L5, "a")
        assert not await client.flush(0.2)
        assert client.get_stats().buffer_size == 1
        with FakeArgus(port=gone.port) as argus:
            assert await client.flush(10)
    assert len(argus.signals) == 1


@pytest.mark.asyncio
async def test_a_server_that_hangs_keeps_the_signals():
    with FakeArgus((1.0, 201, {}, {})) as argus:
        async with ArgusClient(argus.url, api_key=KEY, timeout=0.1) as client:
            await client.emit_signal(L5, "a")
            assert await client.flush()
    assert len(argus.requests) == 2


@pytest.mark.asyncio
@pytest.mark.parametrize("status", [301, 400, 401, 403, 404, 413, 500])
async def test_refusals_are_final_and_reported_once(status, caplog):
    refusal = (status, {"error": f"because {KEY}\n of this"}, {"Location": "http://127.0.0.1:1/"})
    with FakeArgus(refusal, refusal) as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            for _ in range(2):
                await client.emit_signal(L5, "a")
                assert await client.flush()
            assert client.get_stats().total_dropped == 2
            assert client.get_stats().buffer_size == 0
    assert len(argus.requests) == 2
    text, = problems(caplog)
    assert str(status) in text and "of this" in text and "\n" not in text


@pytest.mark.asyncio
async def test_partial_success_reports_only_what_was_refused(caplog):
    answer = {"accepted": 2, "rejected": 1, "errors": [{"index": 1, "error": "timestamp must be"}]}
    with FakeArgus((207, answer, {})) as argus:
        async with ArgusClient(argus.url, api_key=KEY, flush_interval=30) as client:
            signals = [built(), built(), built()]
            assert await client.send_signals(signals) == 3
            assert await client.flush()
            assert client.get_stats().total_dropped == 1
    assert len(argus.requests) == 1
    text, = problems(caplog)
    assert "timestamp must be" in text and signals[1].signal_id in text
    assert signals[0].signal_id not in text and signals[2].signal_id not in text


@pytest.mark.asyncio
async def test_signals_for_another_app_do_not_take_others_with_them():
    """The server refuses a whole request if one signal in it names another app."""
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, app_id="mine", api_key=KEY) as client:
            await client.send_signals([built(), built(app_id="other"), built()])
            await client.flush()
    assert [[s["source"]["appId"] for s in r[3]] for r in argus.requests] == [["mine"], ["other"], ["mine"]]


# Limits


@pytest.mark.asyncio
async def test_the_buffer_is_bounded(caplog):
    with FakeArgus((0.3, 503, {}, {})) as argus:
        async with ArgusClient(argus.url, api_key=KEY, buffer_size=5) as client:
            assert [await client.emit_signal(L5, "a") for _ in range(8)] == [True] * 5 + [False] * 3
            stats = client.get_stats()
            assert (stats.buffer_size, stats.total_emitted, stats.total_dropped) == (5, 5, 3)
            assert await client.flush()
    assert len({s["signalId"] for s in argus.signals}) == 5
    assert len([text for text in problems(caplog) if "full" in text]) == 1


@pytest.mark.asyncio
async def test_requests_stay_below_the_limits_of_the_server(monkeypatch, caplog):
    monkeypatch.setattr(_sender, "MAX_SIGNAL_BYTES", 5000)
    monkeypatch.setattr(_sender, "MAX_BATCH_BYTES", 3500)
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY, batch_size=4, flush_interval=30) as client:
            sent = [built() for _ in range(10)] + [built(finish_reason="x" * 2000) for _ in range(2)]
            assert await client.send_signals(sent + [built(finish_reason="x" * 5000)]) == 12
            await client.flush()
    assert [len(r[3]) for r in argus.requests] == [4, 4, 3, 1]
    assert any("too large" in text for text in problems(caplog))


@pytest.mark.asyncio
async def test_flush_interval_gathers_signals():
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY, flush_interval=30, batch_size=3) as client:
            await client.emit_signal(L5, "a")
            await asyncio.sleep(0.1)
            assert not argus.requests
            await client.emit_signal(L5, "a")
            await client.emit_signal(L5, "a")
            for _ in range(500):  # far less than flush_interval
                if argus.requests:
                    break
                await asyncio.sleep(0.01)
            assert [len(r[3]) for r in argus.requests] == [3]
            await client.emit_signal(L5, "a")
            assert await client.flush()
            await client.emit_signal(L5, "a")
    assert [len(r[3]) for r in argus.requests] == [3, 1, 1]


# The application comes first


@pytest.mark.asyncio
async def test_a_slow_server_does_not_slow_the_application():
    times = []
    with FakeArgus(*[(0.5, 503, {}, {})] * 20) as argus:
        async with ArgusClient(argus.url, api_key=KEY, close_timeout=0.1) as client:
            for _ in range(500):
                start = time.perf_counter()
                await client.emit_signal(L5, "a", context={"output_tokens": 1, "finish_reason": "stop"})
                times.append(time.perf_counter() - start)
    # The median: on a busy machine the slowest calls tell about the machine
    assert sorted(times)[len(times) // 2] < 0.005


@pytest.mark.asyncio
async def test_closing_is_quick_if_the_server_hangs(caplog):
    with FakeArgus((3.0, 201, {}, {})) as argus:
        client = ArgusClient(argus.url, api_key=KEY, close_timeout=0.2)
        async with client:
            await client.emit_signal(L5, "a")
            start = time.monotonic()
        assert time.monotonic() - start < 1
    assert any("lost" in text for text in problems(caplog))
    assert await client.emit_signal(L5, "a") is False


@pytest.mark.asyncio
async def test_closing_tries_again_at_once(monkeypatch):
    monkeypatch.setattr(_sender, "FIRST_WAIT", 30)
    with FakeArgus((503, {}, {})) as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            await client.emit_signal(L5, "a")
            assert not await client.flush(0.3)
    assert len(argus.requests) == 2


@pytest.mark.asyncio
async def test_emitting_never_raises(caplog):
    class Hostile:
        def __str__(self):
            raise RuntimeError("no")

    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            assert await client.emit_signal("no layer", "a") is False
            assert await client.emit_signal(L5, Hostile()) is False
            assert await client.emit_signal(L5, "a", context="no dict") is False
            assert await client.send_signals([None, built()]) == 1
            assert await client.emit_signal(L5, "a", context={"finish_reason": Hostile()}) is True
    assert len(argus.signals) == 2


@pytest.mark.asyncio
async def test_signals_can_come_from_other_threads():
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key=KEY) as client:
            threads = [threading.Thread(target=lambda: [client.emit_nowait(L5, "a") for _ in range(50)]) for _ in range(4)]
            for thread in threads:
                thread.start()
            await asyncio.to_thread(lambda: [thread.join() for thread in threads])
            assert await client.flush()
    assert len({s["signalId"] for s in argus.signals}) == 200


@pytest.mark.asyncio
async def test_emit_signal_json_waits_for_the_answer():
    with FakeArgus((503, {}, {})) as argus:
        async with ArgusClient(argus.url, app_id="mine", api_key=KEY) as client:
            assert await client.emit_signal_json(L5, "a") is False
            assert await client.emit_signal_json(L5, "a") is True
    assert len(argus.requests) == 2


# Keys over plain HTTP


@pytest.mark.parametrize("url, warned", [
    ("http://argus.example.com:8080", True), ("HTTP://10.0.0.5", True), ("http://localhost.example.com", True),
    ("http://127.0.0.1.example.com", True), ("http://u:pw@argus.example.com", True),
    ("https://argus.example.com", False), ("http://localhost:8080", False), ("http://127.1.2.3", False),
    ("http://[::1]:8080", False), ("http://argus.localhost", False)])
def test_warns_about_a_key_over_plain_http(url, warned, caplog):
    ArgusClient(url)
    assert not [text for text in problems(caplog) if "plain http" in text]
    ArgusClient(url, api_key=KEY)
    found = [text for text in problems(caplog) if "plain http" in text]
    assert len(found) == warned
    assert "pw" not in "".join(found)


@pytest.mark.asyncio
@pytest.mark.parametrize("url", ["localhost:8080", "http://[::1", "ftp://x", ""])
async def test_a_url_that_makes_no_sense_is_reported_at_start(url, caplog):
    client = ArgusClient(url, api_key=KEY)
    assert any("base_url" in text for text in problems(caplog))
    async with client:
        await client.emit_signal(L5, "a")
        assert await client.flush()  # not tried again


def test_warns_without_a_key(caplog):
    async def run():
        async with ArgusClient("http://127.0.0.1:1"):
            pass
    asyncio.run(run())
    assert any("api_key" in text for text in problems(caplog))
