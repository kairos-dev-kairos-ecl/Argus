"""Connectors, decorators and the buffer never raise into the application or hold it up."""

import asyncio
import threading
import time

import pytest

from sdk import decorator
from sdk.buffer import SignalBuffer
from sdk.client import ArgusClient, Layer
from sdk.connector import BaseConnector, BufferedConnector, ConnectorType, NoOpConnector, Sensor, observe
from sdk.signal_builder import SignalBuilder
from sdk.tests.fake_argus import FakeArgus

L10 = Layer.L10_APPLICATION


def in_thread(function):
    """Runs function in a thread without an event loop, as frameworks do, and returns what it gave."""
    result = []

    def run():
        try:
            result.append(function())
        except Exception as e:
            result.append(e)
    thread = threading.Thread(target=run)
    thread.start()
    thread.join()
    return result[0]


@pytest.mark.asyncio
async def test_decorated_sync_functions_work_in_threads():
    calls = []
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key="k") as client:
            @decorator.observe(L10, "work", client=client)
            def work():
                calls.append(1)
                return "result"

            assert await asyncio.to_thread(in_thread, work) == "result"
            assert work() == "result"
            assert await client.flush()
    assert len(calls) == 2
    assert [s["category"] for s in argus.signals] == ["work", "work"]


def test_decorated_sync_functions_work_without_a_client_that_is_open():
    client = ArgusClient("http://127.0.0.1:1", api_key="k")
    assert decorator.observe(L10, "work", client=client)(lambda: "result")() == "result"
    sensor = Sensor(config={"base_url": "http://127.0.0.1:1", "api_key": "k"})
    assert observe(sensor, L10, "work")(lambda: "result")() == "result"
    assert observe(Sensor(ConnectorType.NOOP), L10, "work")(lambda: "result")() == "result"


@pytest.mark.asyncio
async def test_sensors_work_in_threads():
    with FakeArgus() as argus:
        async with Sensor(config={"base_url": argus.url, "api_key": "k"}) as sensor:
            work = observe(sensor, L10, "work")(lambda: "result")
            assert work() == "result"  # opens the client
            await asyncio.sleep(0.05)
            assert await asyncio.to_thread(in_thread, work) == "result"
    assert len(argus.signals) == 2


@pytest.mark.asyncio
async def test_a_connector_that_raises_does_not_harm():
    class Broken(BaseConnector):
        async def send(self, signal):
            raise RuntimeError("broken")

        async def close(self):
            raise RuntimeError("broken")

    sensor = Sensor(ConnectorType.NOOP)
    sensor.connector = Broken({})

    @observe(sensor, L10, "work")
    async def work():
        return "result"

    assert await work() == "result"
    assert observe(sensor, L10, "work")(lambda: "result")() == "result"
    assert await sensor.emit(L10, "a") is False
    await sensor.close()


@pytest.mark.asyncio
@pytest.mark.parametrize("kind", [ConnectorType.DIRECT, ConnectorType.BUFFER])
async def test_connectors_send_and_do_not_wait(kind):
    with FakeArgus((0.5, 503, {}, {"Retry-After": "0"})) as argus:
        config = {"base_url": argus.url, "api_key": "k", "app_id": "mine", "close_timeout": 10,
                  "max_batch_size": 5, "flush_interval_seconds": 60}
        async with Sensor(kind, config) as sensor:
            await sensor.emit(L10, "first")  # opens the client
            start = time.perf_counter()
            for _ in range(9):
                assert await sensor.emit(L10, "a")
            assert time.perf_counter() - start < 0.2
    assert len({s["signalId"] for s in argus.signals}) == 10
    assert argus.signals[0]["source"]["appId"] == "mine"
    headers = {name.lower(): value for name, value in argus.requests[0][2].items()}
    assert headers["x-argus-api-key"] == "k"


@pytest.mark.asyncio
async def test_connectors_name_no_app_unless_told():
    with FakeArgus() as argus:
        async with Sensor(config={"base_url": argus.url, "api_key": "k"}) as sensor:
            await sensor.emit_error(L10, "a", ValueError("no"))
    signal, = argus.signals
    assert "appId" not in signal["source"]
    assert signal["contextL10"] == {"errorMessage": "no", "customAttributes": {"error_type": "ValueError"}}


@pytest.mark.asyncio
async def test_buffer_takes_signals_while_it_flushes_and_stays_bounded():
    buffer = SignalBuffer(max_size=2)
    await buffer.add("a")
    await buffer.add("b")

    async def slow_and_failing(signals):
        # Before, this waited for the flush to end
        assert await asyncio.wait_for(buffer.add("c"), 0.1) is False
        raise RuntimeError("unreachable")

    assert await buffer.flush(slow_and_failing) == 0
    assert list(buffer.buffer) == ["a", "b"]
    assert buffer.drop_counter == 1


@pytest.mark.asyncio
async def test_drop_counter_signal_is_one_that_the_server_accepts():
    buffer = SignalBuffer()
    buffer.drop_counter = 5
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key="k") as client:
            await buffer.emit_drop_counter_signal(client.send_signals, "", "1", "1", "test", "i")
    assert argus.signals[0]["contextL10"] == {"customAttributes": {"dropped_signals": "5"}}


@pytest.mark.asyncio
async def test_buffer_counts_what_the_client_dropped():
    buffer = SignalBuffer()
    async with ArgusClient("http://127.0.0.1:1", api_key="k", buffer_size=2, close_timeout=0) as client:
        for _ in range(5):
            await buffer.add(SignalBuilder.build(10, "a", "", "1", "1", "test", "i"))
        assert await buffer.flush(client.send_signals) == 2
        assert (buffer.drop_counter, buffer.get_stats().total_dropped, len(buffer.buffer)) == (3, 3, 0)
        # The buffer of the client is still full, so the report is dropped too
        await buffer.emit_drop_counter_signal(client.send_signals, "", "1", "1", "test", "i")
        assert buffer.drop_counter == 3


@pytest.mark.asyncio
async def test_text_of_exceptions_is_cut():
    """It can have a whole prompt in it."""
    def fail():
        raise ValueError("x" * 5000)

    async def fail_async():
        raise ValueError("x" * 5000)

    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key="k") as client:
            sensor = Sensor(config={"base_url": argus.url, "api_key": "k"})
            for wrap in (decorator.observe(L10, "a", client=client), observe(sensor, L10, "a")):
                with pytest.raises(ValueError):
                    wrap(fail)()
                with pytest.raises(ValueError):
                    await wrap(fail_async)()
            await sensor.close()
    assert [len(s["contextL10"]["errorMessage"]) for s in argus.signals] == [1000] * 4
