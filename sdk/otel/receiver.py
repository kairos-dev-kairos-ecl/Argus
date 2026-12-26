"""
OTLPReceiver - Converts OTLP spans to Argus signals and sends them
"""

import asyncio
import logging
from typing import Any, Dict, List, Callable, Optional

from .converter import OTLPToArgusConverter
from sdk import ArgusClient

logger = logging.getLogger(__name__)


class OTLPReceiver:
    """
    OTLP Receiver that converts OpenTelemetry spans to Argus signals.

    It does not listen on a port. Give it the requests that your server gets.

    Usage:
        receiver = OTLPReceiver(argus_client)
        await receiver.process_trace_service_request(request)
        await receiver.shutdown()
    """

    def __init__(
        self,
        argus_client: ArgusClient,
        app_id: Optional[str] = None,
        sdk_version: str = "0.1.0",
        batch_size: int = 100,
        flush_interval_seconds: float = 1.0,
    ):
        self.argus_client = argus_client
        self.app_id = app_id
        self.sdk_version = sdk_version
        self.batch_size = batch_size
        self.flush_interval_seconds = flush_interval_seconds
        self.signal_queue: List[Dict[str, Any]] = []
        self.flush_task: Optional[asyncio.Task] = None

    async def process_trace_service_request(self, request: Dict[str, Any]) -> None:
        """
        Process an OTLP ExportTraceServiceRequest.

        Args:
            request: OTLP trace export request (from protobuf JSON)
        """
        # Extract spans from resource spans
        for resource_span in request.get("resourceSpans", []):
            resource = resource_span.get("resource", {})

            # Extract resource attributes
            resource_attrs = {}
            for attr in resource.get("attributes", []):
                key = attr.get("key", "")
                value = attr.get("value", {})
                if "stringValue" in value:
                    resource_attrs[key] = value["stringValue"]

            # Process scope spans
            for scope_span in resource_span.get("scopeSpans", []):
                for span in scope_span.get("spans", []):
                    # Convert span to Argus signal
                    try:
                        signal = OTLPToArgusConverter.convert_span(
                            span,
                            app_id=self.app_id,
                            sdk_version=self.sdk_version,
                            resource_attributes=resource_attrs,
                        )
                    except Exception as e:
                        logger.warning("Failed to convert span: %s", type(e).__name__)
                        continue

                    # Queue signal for emission
                    await self._queue_signal(signal)

    async def _queue_signal(self, signal: Any) -> None:
        """Queue a signal for batch emission"""
        self.signal_queue.append(signal)

        if len(self.signal_queue) >= self.batch_size:
            await self._flush_signals()

    async def _flush_signals(self) -> None:
        """Flush queued signals to Argus"""
        if not self.signal_queue:
            return

        signals_to_emit = self.signal_queue.copy()
        self.signal_queue.clear()

        try:
            await self.argus_client.send_signals(signals_to_emit)
        except Exception as e:
            logger.error("Failed to emit signals: %s", type(e).__name__)

    async def start_periodic_flush(self) -> None:
        """Start periodic flushing of queued signals"""
        async def flush_loop():
            while True:
                try:
                    await asyncio.sleep(self.flush_interval_seconds)
                    await self._flush_signals()
                except asyncio.CancelledError:
                    # Flush remaining signals on shutdown
                    await self._flush_signals()
                    break
                except Exception as e:
                    logger.error("Error in flush loop: %s", type(e).__name__)

        self.flush_task = asyncio.create_task(flush_loop())

    async def stop_periodic_flush(self) -> None:
        """Stop periodic flushing"""
        if self.flush_task:
            self.flush_task.cancel()
            try:
                await self.flush_task
            except asyncio.CancelledError:
                pass

    async def shutdown(self) -> None:
        """Shutdown receiver and flush remaining signals"""
        await self.stop_periodic_flush()
        await self._flush_signals()


class OTLPGRPCReceiver:
    """
    gRPC receiver for OTLP (implements opentelemetry.proto.collector.trace.v1.TraceService)

    This is a simplified implementation that demonstrates span conversion.
    For production, use the official OpenTelemetry Collector or contrib receivers.
    """

    def __init__(self, argus_client: ArgusClient):
        self.converter = OTLPToArgusConverter()
        self.argus_client = argus_client
        self.receiver = OTLPReceiver(argus_client)

    async def export(self, request: Dict[str, Any]) -> Dict[str, Any]:
        """
        Export traces (called by gRPC framework).

        Args:
            request: ExportTraceServiceRequest protobuf (as dict/JSON)

        Returns:
            ExportTraceServiceResponse
        """
        try:
            await self.receiver.process_trace_service_request(request)
            # The client gathers signals itself. Here they would wait for the next request
            await self.receiver._flush_signals()
            return {
                "partial_success": {
                    "rejectedSpans": 0,
                    "errorMessage": "",
                }
            }
        except Exception as e:
            logger.error("Error exporting traces: %s", type(e).__name__)
            return {
                "partial_success": {
                    "rejectedSpans": 1,
                    "errorMessage": "the request could not be read",
                }
            }

    async def shutdown(self) -> None:
        """Pass what is left to the client. Closing the client sends it"""
        await self.receiver.shutdown()
