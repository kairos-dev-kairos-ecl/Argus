"""
Argus Connector Package
High-level API for emitting signals through configurable backends.
Abstracts away signal creation, batching, and routing.
"""

import asyncio
from typing import Any, Dict, Optional, List
from enum import Enum
from abc import ABC, abstractmethod
import logging

from sdk.client import ArgusClient, Layer, Severity
from sdk.signal_builder import error_text

logger = logging.getLogger(__name__)


class ConnectorType(Enum):
    """Supported connector backends"""
    DIRECT = "direct"           # HTTP POST to Argus
    HTTP = "http"               # HTTP POST to Argus
    OTLP = "otlp"               # OpenTelemetry Protocol
    BUFFER = "buffer"           # Buffered (batch) mode
    KAFKA = "kafka"             # Kafka topic (future)
    NOOP = "noop"               # No-op for testing


class BaseConnector(ABC):
    """Base connector interface"""

    def __init__(self, config: Dict[str, Any]):
        self.config = config
        self.enabled = True
        self._queue: List[Dict[str, Any]] = []
        self._tasks: set = set()

    @abstractmethod
    async def send(self, signal: Dict[str, Any]) -> bool:
        """Send a signal. Return True if successful."""
        pass

    def send_nowait(self, signal: Dict[str, Any]) -> bool:
        """Send a signal from code that is not async. Needs a running event loop."""
        try:
            loop = asyncio.get_running_loop()
        except RuntimeError:
            logger.debug("No event loop is running, the signal is dropped")
            return False
        task = loop.create_task(self.send(signal))
        # The loop itself keeps no strong reference
        self._tasks.add(task)
        task.add_done_callback(self._sent)
        return True

    def _sent(self, task: asyncio.Task):
        self._tasks.discard(task)
        if not task.cancelled() and task.exception():
            logger.error("Failed to emit signal: %s", type(task.exception()).__name__)

    @abstractmethod
    async def close(self):
        """Cleanup resources"""
        pass

    def close_sync(self):
        """The same as close for code that is not async, if the connector has it"""


class DirectConnector(BaseConnector):
    """Sends signals in the background, each as soon as possible"""

    def __init__(self, config: Dict[str, Any]):
        super().__init__(config)
        self.client = ArgusClient(
            base_url=config.get("base_url", "http://localhost:8080"),
            app_id=config.get("app_id"),
            app_version=config.get("app_version", "0.1.0"),
            environment=config.get("environment", "dev"),
            timeout=config.get("timeout", 30.0),
            api_key=config.get("api_key"),
            **self._buffering(config),
        )
        self._opened = False

    def _buffering(self, config: Dict[str, Any]) -> Dict[str, Any]:
        return {name: config[name] for name in ("buffer_size", "close_timeout") if name in config}

    def _open(self):
        # Only once: a signal after close() is dropped
        if not self._opened:
            self._opened = True
            self.client.open()

    async def send(self, signal: Dict[str, Any]) -> bool:
        """Take a signal. Returns False if it is dropped"""
        try:
            self._open()
            return await self.client.emit_signal(**signal)
        except Exception as e:
            logger.error("Failed to emit signal: %s", type(e).__name__)
            return False

    def send_nowait(self, signal: Dict[str, Any]) -> bool:
        """The same as send, from any thread and without an event loop"""
        self._open()
        return self.client.emit_nowait(**signal)

    async def close(self):
        """Send remaining signals, for a limited time, and close the client"""
        await self.client.close()

    def close_sync(self):
        self.client.close_sync()


class BufferedConnector(DirectConnector):
    """Waits for max_batch_size signals or flush_interval_seconds before it sends"""

    def __init__(self, config: Dict[str, Any]):
        self.max_batch_size = config.get("max_batch_size", 100)
        self.flush_interval_seconds = config.get("flush_interval_seconds", 5.0)
        super().__init__(config)

    def _buffering(self, config: Dict[str, Any]) -> Dict[str, Any]:
        return {
            "buffer_size": max(1000, self.max_batch_size),
            **super()._buffering(config),
            "batch_size": self.max_batch_size,
            "flush_interval": self.flush_interval_seconds,
        }

    async def flush(self):
        """Send all buffered signals now and wait for that, for 5 seconds at most"""
        if self._opened:
            await self.client.flush()


class NoOpConnector(BaseConnector):
    """No-op connector for testing"""

    async def send(self, signal: Dict[str, Any]) -> bool:
        logger.debug(f"NoOp: {signal.get('category')}")
        return True

    async def close(self):
        pass


def _error_context(error: Exception) -> Dict[str, Any]:
    return {"error": error_text(error), "error_type": type(error).__name__}


class Sensor:
    """High-level sensor API for emitting signals"""

    def __init__(
        self,
        connector_type: ConnectorType = ConnectorType.DIRECT,
        config: Optional[Dict[str, Any]] = None,
    ):
        self.connector_type = connector_type
        self.config = config or {}
        self.connector = self._create_connector()
        self.trace_id: Optional[str] = None

    def _create_connector(self) -> BaseConnector:
        """Create connector based on type"""
        if self.connector_type == ConnectorType.DIRECT:
            return DirectConnector(self.config)
        elif self.connector_type == ConnectorType.BUFFER:
            return BufferedConnector(self.config)
        elif self.connector_type == ConnectorType.NOOP:
            return NoOpConnector(self.config)
        else:
            raise ValueError(f"Unknown connector type: {self.connector_type}")

    def set_trace_id(self, trace_id: str):
        """Set trace ID for signal correlation"""
        self.trace_id = trace_id

    async def emit(
        self,
        layer: Layer,
        category: str,
        severity: Severity = Severity.INFO,
        context: Optional[Dict[str, Any]] = None,
        duration_ms: Optional[float] = None,
    ) -> bool:
        """Emit a signal. Never raises, and does not wait for the server"""
        try:
            return await self.connector.send(self._signal(layer, category, severity, context, duration_ms))
        except Exception as e:
            logger.error("Failed to emit signal: %s", type(e).__name__)
            return False

    def emit_nowait(
        self,
        layer: Layer,
        category: str,
        severity: Severity = Severity.INFO,
        context: Optional[Dict[str, Any]] = None,
        duration_ms: Optional[float] = None,
    ) -> bool:
        """
        The same as emit for code that is not async, in any thread.
        """
        try:
            return self.connector.send_nowait(self._signal(layer, category, severity, context, duration_ms))
        except Exception as e:
            logger.error("Failed to emit signal: %s", type(e).__name__)
            return False

    def _signal(self, layer, category, severity, context, duration_ms) -> Dict[str, Any]:
        return {
            "layer": layer,
            "category": category,
            "severity": severity,
            "context": context or {},
            "duration_ms": duration_ms,
            "trace_id": self.trace_id,
        }

    async def emit_error(
        self,
        layer: Layer,
        category: str,
        error: Exception,
        duration_ms: Optional[float] = None,
    ) -> bool:
        """Emit an error signal"""
        return await self.emit(
            layer=layer,
            category=category,
            severity=Severity.HIGH,
            context=_error_context(error),
            duration_ms=duration_ms,
        )

    async def close(self):
        """Cleanup resources"""
        try:
            await self.connector.close()
        except Exception as e:
            logger.error("Failed to close the connector: %s", type(e).__name__)

    def close_sync(self):
        """The same as close for code that is not async"""
        try:
            self.connector.close_sync()
        except Exception as e:
            logger.error("Failed to close the connector: %s", type(e).__name__)

    async def __aenter__(self):
        """Async context manager entry"""
        return self

    async def __aexit__(self, exc_type, exc_val, exc_tb):
        """Async context manager exit"""
        await self.close()


class ObservedFunction:
    """Decorator class for observing functions"""

    def __init__(
        self,
        sensor: Sensor,
        layer: Layer,
        category: str,
        severity: Severity = Severity.INFO,
    ):
        self.sensor = sensor
        self.layer = layer
        self.category = category
        self.severity = severity

    def __call__(self, func):
        """Decorate function"""
        async def async_wrapper(*args, **kwargs):
            import time
            start = time.time()
            try:
                result = await func(*args, **kwargs)
                duration_ms = (time.time() - start) * 1000
                await self.sensor.emit(
                    layer=self.layer,
                    category=self.category,
                    severity=self.severity,
                    duration_ms=duration_ms,
                )
                return result
            except Exception as e:
                duration_ms = (time.time() - start) * 1000
                await self.sensor.emit_error(
                    layer=self.layer,
                    category=self.category,
                    error=e,
                    duration_ms=duration_ms,
                )
                raise

        def sync_wrapper(*args, **kwargs):
            import time
            start = time.time()
            try:
                result = func(*args, **kwargs)
            except Exception as e:
                self.sensor.emit_nowait(
                    layer=self.layer,
                    category=self.category,
                    severity=Severity.HIGH,
                    context=_error_context(e),
                    duration_ms=(time.time() - start) * 1000,
                )
                raise
            self.sensor.emit_nowait(
                layer=self.layer,
                category=self.category,
                severity=self.severity,
                duration_ms=(time.time() - start) * 1000,
            )
            return result

        if asyncio.iscoroutinefunction(func):
            return async_wrapper
        else:
            return sync_wrapper


def observe(
    sensor: Sensor,
    layer: Layer,
    category: str,
    severity: Severity = Severity.INFO,
):
    """Decorator for observing function execution"""
    return ObservedFunction(sensor, layer, category, severity)


# Singleton sensor instance (optional)
_default_sensor: Optional[Sensor] = None


def init_default_sensor(
    connector_type: ConnectorType = ConnectorType.DIRECT,
    config: Optional[Dict[str, Any]] = None,
):
    """Initialize default sensor"""
    global _default_sensor
    _default_sensor = Sensor(connector_type=connector_type, config=config)


def get_default_sensor() -> Sensor:
    """Get default sensor instance"""
    global _default_sensor
    if _default_sensor is None:
        init_default_sensor()
    return _default_sensor
