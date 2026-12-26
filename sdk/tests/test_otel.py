"""Spans become signals that a server accepts."""

import time

import pytest

from sdk.client import ArgusClient
from sdk.otel import OTLPReceiver, OTLPToArgusConverter
from sdk.otel.receiver import OTLPGRPCReceiver
from sdk.tests.fake_argus import FakeArgus


def attributes(**values):
    return [{"key": name.replace("__", "."), "value": {"stringValue": value}} for name, value in values.items()]


def span(**changes):
    now = time.time_ns()
    return {"traceId": "t" * 32, "spanId": "s" * 16, "name": "my span", "kind": 0,
            "startTimeUnixNano": str(now), "endTimeUnixNano": str(now + 5_000_000), **changes}


def test_service_name_is_not_the_app():
    signal = OTLPToArgusConverter.convert_span(span(attributes=attributes(service__name="billing")))
    assert signal.source.app_id == ""
    assert signal.context_l10.custom_attributes["service.name"] == "billing"
    signal = OTLPToArgusConverter.convert_span(span(attributes=attributes(service__name="billing")), app_id="mine")
    assert signal.source.app_id == "mine"


def test_error_message():
    signal = OTLPToArgusConverter.convert_span(span(status={"code": 2, "message": "broken"}))
    assert signal.context_l10.error_message == "broken"


@pytest.mark.asyncio
@pytest.mark.parametrize("client_app, receiver_app, want", [
    (None, None, None), ("mine", None, "mine"), ("mine", "yours", "yours")])
async def test_receiver_sends_the_spans(client_app, receiver_app, want):
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, app_id=client_app, api_key="k") as client:
            receiver = OTLPReceiver(client, **({"app_id": receiver_app} if receiver_app else {}))
            await receiver.process_trace_service_request({"resourceSpans": [{
                "resource": {"attributes": attributes(service__name="billing", service__version="7")},
                "scopeSpans": [{"spans": [span(), {"startTimeUnixNano": "nonsense"}, span(kind=2)]}]}]})
            await receiver.shutdown()
    first, second = argus.signals
    assert first["source"].get("appId") == want
    assert first["source"]["appVersion"] == "7"
    assert first["spanId"] == "s" * 16
    assert first["category"] == "otel.my_span"
    assert first["contextL10"]["customAttributes"]["service.name"] == "billing"
    assert second["layer"] == "L7_RAG_RETRIEVAL"
    assert "billing" in second["source"]["instanceId"]


def request(*spans):
    return {"resourceSpans": [{"scopeSpans": [{"spans": list(spans)}]}]}


@pytest.mark.parametrize("start", ["1798000000000000000", "1798000000123456789"])
def test_spans_that_start_together_do_not_replace_each_other(start):
    """The table keeps one signal for each app, layer and time."""
    spans = [span(spanId="%016x" % i, startTimeUnixNano=start) for i in range(20)]
    times = [OTLPToArgusConverter.convert_span(s).timestamp.ToNanoseconds() for s in spans]
    assert len(set(times)) == 20
    assert all(0 <= t - int(start) < 1_000_000 for t in times)
    # The same span sent again has the same time, so that it is stored once
    assert times == [OTLPToArgusConverter.convert_span(s).timestamp.ToNanoseconds() for s in spans]


def test_a_span_without_a_start_gets_one_time():
    """Without it the server would give each attempt to send the span a time of its own."""
    first, second = (OTLPToArgusConverter.convert_span(span(startTimeUnixNano="0")) for _ in range(2))
    assert abs(first.timestamp.ToNanoseconds() - time.time_ns()) < 5_000_000_000
    assert first.timestamp.ToNanoseconds() != second.timestamp.ToNanoseconds()


@pytest.mark.asyncio
async def test_grpc_receiver_sends_a_few_spans_and_can_be_shut_down():
    with FakeArgus() as argus:
        async with ArgusClient(argus.url, api_key="k") as client:
            receiver = OTLPGRPCReceiver(client)
            answer = await receiver.export(request(span(), span()))
            assert answer["partial_success"]["rejectedSpans"] == 0
            assert await client.flush()
            assert len(argus.signals) == 2
            await receiver.shutdown()
