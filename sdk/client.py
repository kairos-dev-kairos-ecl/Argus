"""
ArgusClient — Emit signals to Argus for detection and monitoring
"""

import asyncio
import logging
import os
import uuid
import weakref
from typing import Any, Dict, Iterable, Optional
from dataclasses import dataclass
from enum import Enum

from . import _sender
from .buffer import BufferStats
from .gen.argus.v1 import signal_pb2
from .signal_builder import SignalBuilder

logger = logging.getLogger(__name__)


class Layer(Enum):
    """10-layer LLM system taxonomy"""
    L1_HARDWARE = 1
    L2_MODEL_WEIGHTS = 2
    L3_TOKENIZER = 3
    L4_TRANSFORMER = 4
    L5_OUTPUT_DECODING = 5
    L6_SAFETY = 6
    L7_RAG_RETRIEVAL = 7
    L8_AGENTS = 8
    L9_API_GATEWAY = 9
    L10_APPLICATION = 10


class Severity(Enum):
    """Signal severity levels"""
    INFO = 1
    LOW = 2
    MEDIUM = 3
    HIGH = 4
    CRITICAL = 5


@dataclass
class SignalContext:
    """Base context for signal emission"""
    layer: Layer
    category: str
    severity: Severity = Severity.INFO
    duration_ms: Optional[float] = None
    trace_id: Optional[str] = None
    parent_span_id: Optional[str] = None


class ArgusClient:
    """
    Sends signals to Argus in the background.

    Emitting puts a signal into a bounded buffer and returns at once. The signal is
    kept and sent again while the server cannot be reached or has no room.

    A thread of the client does the sending, so signals can come from any thread and
    any event loop, or from code without one. It starts with the first signal.

    Usage:
        async with ArgusClient("https://argus.example.com", api_key=key) as client:
            await client.emit_signal(
                layer=Layer.L5_OUTPUT_DECODING,
                category="inference.completion",
                severity=Severity.HIGH,
                context={...}
            )

    In code that is not async, use `with` in place of `async with`, and emit_nowait,
    flush_sync and close_sync.

    Args:
        app_id: the app that the API key is for. Without it the server takes the app
            from the key. It refuses signals that name another
        timeout: seconds to wait for an answer of the server
        buffer_size: how many signals can wait. More are dropped
        batch_size: how many signals to send in one request, at most
        flush_interval: seconds to wait for a batch to fill up
        close_timeout: seconds that closing may take to send the rest, also at the end of a
            program that has not closed the client
    """

    def __init__(
        self,
        base_url: str = "http://localhost:8080",
        app_id: Optional[str] = None,
        app_version: str = "0.1.0",
        sdk_version: str = "0.1.0",
        environment: str = "test",
        timeout: float = 30.0,
        api_key: Optional[str] = None,
        buffer_size: int = 1000,
        batch_size: int = 100,
        flush_interval: float = 0.0,
        close_timeout: float = 5.0,
    ):
        self.base_url = base_url.rstrip("/")
        self.app_id = app_id
        self.app_version = app_version
        self.sdk_version = sdk_version
        self.environment = environment
        self.timeout = timeout
        self.api_key = _sender.check_target(self.base_url, api_key)
        self.buffer_size = buffer_size
        self.batch_size = batch_size
        self.flush_interval = flush_interval
        self.close_timeout = close_timeout
        self.instance_id = str(uuid.uuid4())[:8]
        self._sender: Optional[_sender.Sender] = None
        self._trace_id: Optional[str] = None

    @property
    def session(self):
        """What sends the signals, or None before the client is opened."""
        return self._sender

    def open(self) -> "ArgusClient":
        """Open the client without a context manager. close or close_sync closes it."""
        if self._sender and not self._sender.closing:
            return self
        if not self.api_key:
            logger.warning("Argus: there is no api_key, and the server refuses signals without one")
        self._sender = _sender.Sender(
            self.base_url, self.api_key, self.app_id, self.timeout,
            self.buffer_size, self.batch_size, self.flush_interval, self.close_timeout)
        # The thread would keep running for a client that is gone
        weakref.finalize(self, self._sender.release).atexit = False
        return self

    async def close(self, timeout: Optional[float] = None) -> None:
        """
        Send what is left, for close_timeout seconds or the given time at most. What
        still waits then is lost, and logged.
        """
        if self._sender:
            await self._sender.close(timeout)

    def close_sync(self, timeout: Optional[float] = None) -> None:
        """The same as close for code that is not async."""
        if self._sender:
            self._sender.close_sync(timeout)

    async def __aenter__(self):
        return self.open()

    async def __aexit__(self, exc_type, exc_val, exc_tb):
        await self.close()

    def __enter__(self):
        return self.open()

    def __exit__(self, exc_type, exc_val, exc_tb):
        self.close_sync()

    def set_trace_id(self, trace_id: str):
        """Set trace ID for subsequent signals"""
        self._trace_id = trace_id

    def get_trace_id(self) -> str:
        """Get or generate trace ID"""
        if not self._trace_id:
            self._trace_id = str(uuid.uuid4())
        return self._trace_id

    async def emit_signal(
        self,
        layer: Layer,
        category: str,
        severity: Severity = Severity.INFO,
        context: Optional[Dict[str, Any]] = None,
        duration_ms: Optional[float] = None,
        trace_id: Optional[str] = None,
        parent_span_id: Optional[str] = None,
    ) -> bool:
        """
        Emit a signal to Argus. This does not wait for the server.

        Returns:
            True if the signal will be sent, False if it is dropped
        """
        taken = self.emit_nowait(layer, category, severity, context, duration_ms, trace_id, parent_span_id)
        # Lets the rest of the application work even if it emits in a loop
        await asyncio.sleep(0)
        return taken

    def emit_nowait(
        self,
        layer: Layer,
        category: str,
        severity: Severity = Severity.INFO,
        context: Optional[Dict[str, Any]] = None,
        duration_ms: Optional[float] = None,
        trace_id: Optional[str] = None,
        parent_span_id: Optional[str] = None,
    ) -> bool:
        """
        The same as emit_signal for code that is not async, in any thread.
        """
        sender = self._opened()
        item = self._build(sender, layer, category, severity, context, duration_ms, trace_id, parent_span_id)
        return item is not None and sender.add(item)

    async def send_signals(self, signals: Iterable[signal_pb2.ArgusSignal]) -> int:
        """
        Emit signals that are already built, such as those of SignalBuilder. Those
        that name no app get the app_id of this client.

        Returns:
            How many of them will be sent. The others are dropped
        """
        sender = self._opened()
        taken = 0
        for signal in signals:
            item = self._pack(sender, signal)
            taken += item is not None and sender.add(item)
            await asyncio.sleep(0)
        return taken

    async def emit_signal_json(
        self,
        layer: Layer,
        category: str,
        severity: Severity = Severity.INFO,
        context: Optional[Dict[str, Any]] = None,
        duration_ms: Optional[float] = None,
        trace_id: Optional[str] = None,
        parent_span_id: Optional[str] = None,
    ) -> bool:
        """
        Send a signal and wait for the answer (for testing/debugging). The signal is
        not kept if that fails.

        Returns:
            True if the server accepted the signal, False otherwise
        """
        sender = self._opened()
        item = self._build(sender, layer, category, severity, context, duration_ms, trace_id, parent_span_id)
        return item is not None and await sender.send_once(item)

    async def flush(self, timeout: float = 5.0) -> bool:
        """
        Wait until the server has answered for all signals emitted so far.

        Returns:
            True if none of them waits any more, False after the timeout
        """
        return await self._opened().flush(timeout)

    def flush_sync(self, timeout: float = 5.0) -> bool:
        """The same as flush for code that is not async."""
        return self._opened().flush_sync(timeout)

    def get_stats(self) -> BufferStats:
        """
        How many signals were taken (total_emitted), were dropped or refused
        (total_dropped) and still wait (buffer_size).
        """
        return self._sender.stats() if self._sender else BufferStats()

    def _opened(self) -> _sender.Sender:
        if not self._sender:
            raise RuntimeError("Client not initialized. Use 'async with' context manager or open().")
        return self._sender

    def _build(self, sender, layer, category, severity, context, duration_ms, trace_id, parent_span_id):
        try:
            number = getattr(layer, "value", layer)
            if context and number in (5, 7, 8):
                context = {"operation": 1, **context}
            signal = SignalBuilder.build(
                layer=number,
                category=category,
                app_id=self.app_id or "",
                app_version=self.app_version,
                sdk_version=self.sdk_version,
                environment=self.environment,
                instance_id=self.instance_id,
                severity=getattr(severity, "value", severity),
                duration_ms=duration_ms,
                trace_id=trace_id or self.get_trace_id(),
                parent_span_id=parent_span_id,
                context=context,
            )
        except Exception as e:
            # Only the type: the text can have what the application passed
            sender.drop("build", f"Argus: a signal could not be built ({type(e).__name__}) and is dropped")
            return None
        return self._pack(sender, signal)

    def _pack(self, sender, signal) -> Optional[_sender.Item]:
        try:
            return _sender.Item(signal.SerializeToString())
        except Exception as e:
            sender.drop("build", f"Argus: a signal could not be built ({type(e).__name__}) and is dropped")
            return None

    @staticmethod
    def _ulid() -> str:
        """Generate a ULID-like unique ID"""
        return SignalBuilder._ulid()


async def main():
    """Test the client"""
    async with ArgusClient(api_key=os.environ.get("ARGUS_API_KEY")) as client:
        success = await client.emit_signal_json(
            layer=Layer.L5_OUTPUT_DECODING,
            category="inference.completion",
            severity=Severity.HIGH,
            context={
                "operation": 1,
                "output_tokens": 50,
                "input_tokens": 20,
                "total_tokens": 70,
                "finish_reason": "stop",
            }
        )
        print(f"Signal accepted: {success}")


if __name__ == "__main__":
    asyncio.run(main())
