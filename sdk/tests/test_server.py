"""
The SDK against a real Argus server.

Run it with sdk/tests/with_server.py, which starts one. Without that these tests are
skipped, and only these.
"""

import asyncio
import json
import os
import socket
import threading
import time
import urllib.parse
import urllib.request
import uuid

import pytest

from sdk import _sender
from sdk.client import ArgusClient, Layer, Severity
from sdk.connector import ConnectorType, Sensor
from sdk.otel import OTLPReceiver
from sdk.signal_builder import SignalBuilder

URL = os.environ.get("ARGUS_TEST_SERVER_URL", "")
APP = os.environ.get("ARGUS_TEST_APP_ID", "")
KEY = os.environ.get("ARGUS_TEST_API_KEY", "")
TOKEN = os.environ.get("ARGUS_TEST_ACCESS_TOKEN", "")

pytestmark = pytest.mark.skipif(
    not URL, reason="needs an Argus server: run it with sdk/tests/with_server.py")

L10 = Layer.L10_APPLICATION


def stored(category):
    query = urllib.parse.urlencode({"app_id": APP, "category": category, "limit": 1000})
    request = urllib.request.Request(f"{URL}/v1/signals?{query}", headers={"Authorization": f"Bearer {TOKEN}"})
    with urllib.request.urlopen(request, timeout=10) as response:
        found = json.load(response)["signals"] or []
    return [signal for signal in found if signal["category"] == category]


async def wait_until_stored(category, count):
    for _ in range(100):
        found = await asyncio.to_thread(stored, category)
        if len(found) >= count:
            break
        await asyncio.sleep(0.2)
    assert len(found) == count
    return found


@pytest.fixture
def category():
    return "sdk.python." + uuid.uuid4().hex


@pytest.mark.asyncio
@pytest.mark.parametrize("app", [APP, None])
async def test_signals_are_stored(app, category):
    async with ArgusClient(URL, app_id=app, api_key=KEY) as client:
        assert await client.emit_signal_json(L10, category, Severity.HIGH, {"user_id": "u", "mine": 1}, 1.5)
        for _ in range(250):
            assert await client.emit_signal(L10, category)
        assert await client.flush(20)
        assert client.get_stats().total_dropped == 0
    await wait_until_stored(category, 251)


@pytest.mark.asyncio
async def test_every_layer_is_accepted(category):
    context = {"operation": 1, "error": "x", "status_code": 200, "gpu_count": 1, "model_id": "m", "input_tokens": 1,
               "num_heads": 1, "safe": True, "query_text": "q", "tool_arguments": {"a": 1}, "decision": 1, "nope": 1}
    signals = [SignalBuilder.build(layer, category, "", "1", "1", "test", "i", context=context) for layer in range(1, 12)]
    async with ArgusClient(URL, api_key=KEY) as client:
        assert await client.send_signals(signals) == 11
        assert await client.flush(20)
        assert client.get_stats().total_dropped == 0
    await wait_until_stored(category, 11)


@pytest.mark.asyncio
@pytest.mark.parametrize("app, key, status", [("another-app", KEY, "403"), (APP, "argus_sk_wrong", "401"), (APP, None, "401")])
async def test_refusals(app, key, status, category, caplog):
    async with ArgusClient(URL, app_id=app, api_key=key) as client:
        await client.emit_signal(L10, category)
        assert await client.flush(20)
        assert client.get_stats().total_dropped == 1
    # Not the text of the log if this fails: it could have the key
    assert (status in caplog.text, bool(KEY) and KEY in caplog.text) == (True, False)


@pytest.mark.asyncio
async def test_only_the_refused_signal_is_missing(category, caplog):
    signals = [SignalBuilder.build(10, category, "", "1", "1", "test", "i") for _ in range(3)]
    signals[1].timestamp.FromSeconds(1)
    async with ArgusClient(URL, api_key=KEY, flush_interval=30) as client:
        await client.send_signals(signals)
        assert await client.flush(20)
        assert client.get_stats().total_dropped == 1
    assert signals[1].signal_id in caplog.text and "timestamp" in caplog.text
    await wait_until_stored(category, 2)


@pytest.mark.asyncio
async def test_signals_wait_for_the_server(category, monkeypatch):
    monkeypatch.setattr(_sender, "FIRST_WAIT", 0.1)
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))  # nobody else gets the port, and nobody listens yet
        port = listener.getsockname()[1]
        async with ArgusClient(f"http://127.0.0.1:{port}", api_key=KEY) as client:
            await client.emit_signal(L10, category)
            assert not await client.flush(3)
            listener.listen()
            threading.Thread(target=forward, args=(listener,), daemon=True).start()
            assert await client.flush(20)
            assert client.get_stats().total_dropped == 0
    await wait_until_stored(category, 1)


def forward(listener):
    """Passes one connection on to the server."""
    target = urllib.parse.urlsplit(URL)
    near, _ = listener.accept()
    far = socket.create_connection((target.hostname, target.port))

    def copy(source, sink):
        try:
            while data := source.recv(65536):
                sink.sendall(data)
            sink.shutdown(socket.SHUT_WR)
        except OSError:
            pass
    threading.Thread(target=copy, args=(far, near), daemon=True).start()
    copy(near, far)


@pytest.mark.asyncio
@pytest.mark.parametrize("kind", [ConnectorType.DIRECT, ConnectorType.BUFFER])
async def test_sensors(kind, category):
    async with Sensor(kind, {"base_url": URL, "api_key": KEY, "close_timeout": 20}) as sensor:
        assert await sensor.emit(L10, category)
        assert await sensor.emit_error(L10, category, ValueError("no"))
    await wait_until_stored(category, 2)


@pytest.mark.asyncio
async def test_spans_of_a_service_with_another_name(category):
    now = time.time_ns()
    span = {"traceId": "a" * 32, "spanId": "b" * 16, "startTimeUnixNano": str(now), "endTimeUnixNano": str(now + 1000),
            "attributes": [{"key": "argus.category", "value": {"stringValue": category}}]}
    async with ArgusClient(URL, api_key=KEY) as client:
        receiver = OTLPReceiver(client)
        await receiver.process_trace_service_request({"resourceSpans": [{
            "resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "billing"}}]},
            "scopeSpans": [{"spans": [span]}]}]})
        await receiver.shutdown()
        assert await client.flush(20)
    await wait_until_stored(category, 1)
