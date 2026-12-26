"""Signals are sent from a thread of the client: any loop, thread or none can emit them."""

import asyncio
import gc
import logging
import os
import pathlib
import subprocess
import sys
import threading
import time

import httpx
import pytest

from sdk import _sender
from sdk.client import ArgusClient, Layer
from sdk.connector import ConnectorType, Sensor
from sdk.signal_builder import SignalBuilder
from sdk.tests.fake_argus import FakeArgus

ROOT = pathlib.Path(__file__).resolve().parents[2]
L7 = Layer.L7_RAG_RETRIEVAL
L10 = Layer.L10_APPLICATION


@pytest.fixture(autouse=True)
def short_waits(monkeypatch):
    monkeypatch.setattr(_sender, "FIRST_WAIT", 0.05)


def categories(argus):
    return sorted(signal["category"] for signal in argus.signals)


def wait_until(condition, seconds=10):
    end = time.monotonic() + seconds
    while not condition() and time.monotonic() < end:
        time.sleep(0.01)
    return condition()


def run_program(text, *args):
    start = time.monotonic()
    done = subprocess.run([sys.executable, "-c", text, *args], cwd=ROOT, capture_output=True, text=True, timeout=60)
    return done, time.monotonic() - start


# The end of a program

NEVER_CLOSED = """
import asyncio, sys
from sdk.connector import ConnectorType, Layer, Sensor
sensor = Sensor(ConnectorType[sys.argv[2]], {"base_url": sys.argv[1], "api_key": "k"})
async def main():
    print([await sensor.emit(Layer.L10_APPLICATION, "s%d" % i) for i in range(5)].count(True))
asyncio.run(main())
"""


@pytest.mark.parametrize("kind", ["DIRECT", "BUFFER"])
def test_a_program_that_never_closes_sends_its_signals(kind):
    with FakeArgus() as argus:
        # A name, because looking it up needs more than an address at the end of a program
        done, _ = run_program(NEVER_CLOSED, argus.url.replace("127.0.0.1", "localhost"), kind)
    assert (done.stdout.strip(), done.stderr, done.returncode) == ("5", "", 0)
    assert categories(argus) == ["s0", "s1", "s2", "s3", "s4"]


def test_the_end_of_a_program_has_a_limit_and_tells_what_is_lost():
    text = """
import sys
from sdk.client import ArgusClient, Layer
client = ArgusClient(sys.argv[1], api_key="k", close_timeout=0.5).open()
for i in range(3): client.emit_nowait(Layer.L10_APPLICATION, "a")
"""
    with FakeArgus(*[(20.0, 201, {}, {})] * 5) as argus:
        done, seconds = run_program(text, argus.url)
    assert done.returncode == 0
    assert "3 signals are lost" in done.stderr
    assert seconds < 15


# Loops and threads


@pytest.mark.parametrize("kind", [ConnectorType.DIRECT, ConnectorType.BUFFER])
def test_one_sensor_works_in_many_loops(kind):
    """Flask has a loop for each async view, and Celery tasks call asyncio.run."""
    with FakeArgus() as argus:
        sensor = Sensor(kind, {"base_url": argus.url, "api_key": "k"})
        for i in range(4):
            assert asyncio.run(sensor.emit(L10, "s%d" % i))
        asyncio.run(sensor.close())
    assert categories(argus) == ["s0", "s1", "s2", "s3"]


def test_a_client_can_be_opened_used_and_closed_in_different_loops():
    with FakeArgus() as argus:
        client = ArgusClient(argus.url, api_key="k")
        asyncio.run(client.__aenter__())
        assert asyncio.run(client.emit_signal(L10, "a"))
        assert asyncio.run(client.flush())
        assert asyncio.run(client.emit_signal_json(L10, "b"))
        assert client.emit_nowait(L10, "c")
        asyncio.run(client.__aexit__(None, None, None))
        assert categories(argus) == ["a", "b", "c"]


def test_a_client_works_without_any_loop():
    with FakeArgus() as argus:
        with ArgusClient(argus.url, api_key="k") as client:
            assert client.emit_nowait(L10, "a")
            assert client.flush_sync()
            assert categories(argus) == ["a"]
            assert client.emit_nowait(L10, "b")
        assert categories(argus) == ["a", "b"]
        assert client.emit_nowait(L10, "c") is False
        client.close_sync()
        assert client.get_stats().total_dropped == 1


def test_a_sensor_works_without_any_loop():
    with FakeArgus() as argus:
        sensor = Sensor(config={"base_url": argus.url, "api_key": "k"})
        assert sensor.emit_nowait(L10, "a")
        sensor.close_sync()
    assert categories(argus) == ["a"]


@pytest.mark.asyncio
async def test_flush_and_close_do_not_block_the_loop():
    ticks = 0

    async def tick():
        nonlocal ticks
        while True:
            await asyncio.sleep(0.01)
            ticks += 1
    ticking = asyncio.create_task(tick())
    with FakeArgus((0.3, 201, {}, {}), (0.3, 201, {}, {})) as argus:
        async with ArgusClient(argus.url, api_key="k") as client:
            await client.emit_signal(L10, "a")
            assert await client.flush()
            await client.emit_signal(L10, "a")
    ticking.cancel()
    assert ticks > 10


def test_closing_ends_the_thread_and_can_be_repeated():
    before = threading.active_count()
    with FakeArgus((0.2, 201, {}, {})) as argus:
        client = ArgusClient(argus.url, api_key="k").open()
        client.emit_nowait(L10, "a")
        sender = client._sender
        threads = [threading.Thread(target=client.close_sync) for _ in range(3)]
        for thread in threads:
            thread.start()
        for thread in threads:
            thread.join(5)
        assert wait_until(lambda: not sender.thread.is_alive())
        assert categories(argus) == ["a"]
    assert wait_until(lambda: threading.active_count() <= before)


def test_a_client_that_is_forgotten_sends_its_signals_and_ends_its_thread():
    with FakeArgus() as argus:
        client = ArgusClient(argus.url, api_key="k", flush_interval=30).open()
        client.emit_nowait(L10, "a")
        thread = client._sender.thread
        del client
        gc.collect()
        assert wait_until(lambda: not thread.is_alive())
    assert categories(argus) == ["a"]


def test_after_the_loop_has_gone_signals_still_arrive():
    with FakeArgus() as argus:
        client = ArgusClient(argus.url, api_key="k")
        asyncio.run(client.__aenter__())
        assert client.emit_nowait(L10, "a") is True
        assert wait_until(lambda: argus.signals)
        client.close_sync()
    assert client.get_stats().total_dropped == 0


# What the thread of the caller does


def embedding(size):
    return {"query_text": "a question", "query_embedding": [i / 7919 - 0.02 for i in range(size)]}


@pytest.mark.asyncio
@pytest.mark.parametrize("size, limit", [(384, 0.001), (3072, 0.004)])
async def test_an_embedding_costs_the_caller_little(size, limit):
    context = embedding(size)
    times = []
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key="k", flush_interval=30, close_timeout=20) as client:
            for _ in range(60):
                start = time.perf_counter()
                await client.emit_signal(L7, "a", context=context)
                times.append(time.perf_counter() - start)
    assert sorted(times)[len(times) // 2] < limit
    assert len(argus.signals) == 60
    assert len(argus.signals[0]["contextL7"]["queryEmbedding"]) == size


@pytest.mark.asyncio
async def test_the_first_signal_does_not_wait_for_the_http_client(monkeypatch):
    """httpx loads the certificates when it starts, which took 0.6 s."""
    create = httpx.AsyncClient

    def slow(*args, **kwargs):
        time.sleep(0.5)
        return create(*args, **kwargs)
    monkeypatch.setattr(httpx, "AsyncClient", slow)
    with FakeArgus() as argus:
        start = time.perf_counter()
        async with ArgusClient(argus.url, api_key="k", close_timeout=20) as client:
            await client.emit_signal(L10, "a")
            assert time.perf_counter() - start < 0.2
    assert len(argus.signals) == 1


@pytest.mark.asyncio
async def test_changing_a_signal_after_sending_it_changes_nothing():
    signal = SignalBuilder.build(10, "before", "", "1", "1", "test", "i")
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key="k", flush_interval=30) as client:
            await client.send_signals([signal])
            signal.category = "after"
    assert categories(argus) == ["before"]


@pytest.mark.asyncio
async def test_a_signal_that_is_too_large_as_json_costs_only_itself(monkeypatch, caplog):
    monkeypatch.setattr(_sender, "MAX_SIGNAL_BYTES", 3000)
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key="k", flush_interval=30) as client:
            await client.emit_signal(L10, "a")
            await client.emit_signal(L7, "large", context=embedding(384))  # 4 bytes a number, but 12 as text
            await client.emit_signal(L10, "b")
            assert await client.flush()
            stats = client.get_stats()
            assert (stats.total_dropped, stats.buffer_size) == (1, 0)
    assert categories(argus) == ["a", "b"]
    assert "too large" in caplog.text


@pytest.mark.asyncio
async def test_an_http_client_that_cannot_start_is_reported(monkeypatch, caplog):
    """As with a wrong SSL_CERT_FILE or a proxy that httpx does not know."""
    def broken(*args, **kwargs):
        raise FileNotFoundError("no certificates")
    monkeypatch.setattr(httpx, "AsyncClient", broken)
    async with ArgusClient("http://127.0.0.1:1", api_key="k") as client:
        await client.emit_signal(L10, "a")
        assert await client.flush()
        assert client.get_stats().total_dropped == 1
        assert await client.emit_signal_json(L10, "a") is False
    assert "no certificates" in caplog.text


# Refused for lack of room


@pytest.mark.asyncio
async def test_signals_that_found_no_room_are_sent_again(caplog):
    errors = [{"index": 0, "error": "queue full"}, {"index": 1, "error": "timestamp must be"},
              {"index": 3, "error": "queue full"}]
    with FakeArgus((207, {"accepted": 1, "rejected": 3, "errors": errors}, {})) as argus:
        async with ArgusClient(argus.url, api_key="k", flush_interval=30) as client:
            signals = [SignalBuilder.build(10, name, "", "1", "1", "test", "i") for name in "abcd"]
            await client.send_signals(signals)
            assert await client.flush()
            assert client.get_stats().total_dropped == 1
    assert [[s["category"] for s in r[3]] for r in argus.requests] == [["a", "b", "c", "d"], ["a", "d"]]
    assert argus.requests[1][3][0] == argus.requests[0][3][0]


# Fork

needs_fork = pytest.mark.skipif(not hasattr(os, "fork"), reason="this system has no fork")


def in_child(function):
    """Runs function in a forked child and returns its exit code: 0 if it gave True."""
    child = os.fork()
    if child == 0:
        code = 1
        try:
            code = 0 if function() else 2
        finally:
            os._exit(code)
    end = time.monotonic() + 20
    while time.monotonic() < end:
        done, status = os.waitpid(child, os.WNOHANG)
        if done:
            return os.waitstatus_to_exitcode(status)
        time.sleep(0.01)
    os.kill(child, 9)
    os.waitpid(child, 0)
    return "hangs"


@needs_fork
@pytest.mark.filterwarnings("ignore:.*fork.*:DeprecationWarning")
def test_after_fork_both_processes_send_their_own_signals_once():
    with FakeArgus() as argus:
        client = ArgusClient(argus.url, api_key="k", flush_interval=0.5).open()
        client.emit_nowait(L10, "first")
        assert client.flush_sync()  # the thread and its connection are there
        client.emit_nowait(L10, "waits in the parent")

        def child():
            return (client.get_stats().buffer_size == 0 and client.emit_nowait(L10, "child")
                    and client.flush_sync() and client.get_stats().total_dropped == 0)
        assert in_child(child) == 0
        assert client.emit_nowait(L10, "parent")
        assert client.flush_sync()
        client.close_sync()
    assert categories(argus) == ["child", "first", "parent", "waits in the parent"]


@needs_fork
@pytest.mark.filterwarnings("ignore:.*fork.*:DeprecationWarning")
def test_fork_while_other_threads_emit():
    with FakeArgus() as argus:
        client = ArgusClient(argus.url, api_key="k", buffer_size=100000, close_timeout=20).open()
        stop = threading.Event()

        def emit():
            while not stop.is_set():
                client.emit_nowait(L10, "parent")
        threads = [threading.Thread(target=emit) for _ in range(4)]
        for thread in threads:
            thread.start()
        try:
            codes = [in_child(lambda: client.emit_nowait(L10, "child") and client.flush_sync(10)) for _ in range(15)]
        finally:
            stop.set()
            for thread in threads:
                thread.join()
        client.close_sync()
    assert codes == [0] * 15
    assert categories(argus).count("child") == 15


@needs_fork
def test_a_forked_program_sends_its_signals_at_its_end():
    text = """
import os, sys, warnings
warnings.simplefilter("ignore")
from sdk.client import ArgusClient, Layer
client = ArgusClient(sys.argv[1], api_key="k", flush_interval=30).open()
client.emit_nowait(Layer.L10_APPLICATION, "parent")
child = os.fork()
if child:
    os.waitpid(child, 0)
else:
    client.emit_nowait(Layer.L10_APPLICATION, "child")
"""
    with FakeArgus() as argus:
        done, _ = run_program(text, argus.url)
    assert (done.stderr, done.returncode) == ("", 0)
    assert categories(argus) == ["child", "parent"]
