"""
SignalBuilder — Construct ArgusSignal messages from context

This module provides utilities for building ArgusSignal protobuf messages
from application context, metrics, and span data.
"""

import json
import logging
import os
import random
import threading
import time
import uuid
from typing import Any, Dict, Optional

from google.protobuf.timestamp_pb2 import Timestamp
from .gen.argus.v1 import signal_pb2

logger = logging.getLogger(__name__)

# Reentrant, as a signal handler can build a signal while this thread does
_time_lock = threading.RLock()
_last_time = 0
# Some clocks stand still for 16 ms at a time
_time_step = max(1, int(time.get_clock_info("time").resolution * 1e9))


def _after_fork() -> None:
    global _time_lock
    _time_lock = threading.RLock()  # a thread that is not in the child can have it


if hasattr(os, "register_at_fork"):
    os.register_at_fork(after_in_child=_after_fork)


def unique_time_ns() -> int:
    """
    The current time, which is never the same twice: Argus stores one signal for each
    app, layer and time, so a second one would replace the first.
    """
    global _last_time
    with _time_lock:
        now = time.time_ns() + random.randrange(_time_step)
        # If the last time is far ahead, the clock was set back
        if now <= _last_time < now + 1_000_000_000:
            now = _last_time + 1
        _last_time = now
        return now


def to_text(value: Any) -> str:
    """Any value as text that fits into a signal."""
    if isinstance(value, bool):
        value = "true" if value else "false"
    elif isinstance(value, (dict, list, tuple)):
        value = json.dumps(value, default=str)
    # Half of a surrogate pair, as cut text can have, cannot be sent
    return str(value).encode("utf-8", "replace").decode()


# The text of an exception can have a whole prompt or document in it
MAX_ERROR_TEXT = 1000


def error_text(error: BaseException) -> str:
    """The text of an exception, which can be empty."""
    try:
        return str(error)[:MAX_ERROR_TEXT]
    except Exception:
        return ""


_CONTEXT_FIELDS = {**{layer: f"context_l{layer}" for layer in range(1, 11)}, 11: "context_l_decision"}
# Where the layers that have a field for it keep the text of an error
_ERROR_FIELDS = ("tool_error", "error_message")
_reported_fields: set = set()


class SignalBuilder:
    """Build ArgusSignal messages from context"""

    @staticmethod
    def build(
        layer: int,
        category: str,
        app_id: str,
        app_version: str,
        sdk_version: str,
        environment: str,
        instance_id: str,
        severity: int = 1,
        duration_ms: Optional[float] = None,
        trace_id: Optional[str] = None,
        span_id: Optional[str] = None,
        parent_span_id: Optional[str] = None,
        context: Optional[Dict[str, Any]] = None,
    ) -> signal_pb2.ArgusSignal:
        """
        Build an ArgusSignal message.

        Args:
            layer: Layer enum value (1-10)
            category: Signal category (e.g., "retrieval.search")
            app_id: Application identifier. If empty, the app is that of the API key
            app_version: Application version
            sdk_version: SDK version
            environment: Environment (dev|staging|prod)
            instance_id: Instance identifier
            severity: Severity level (1-5)
            duration_ms: Operation duration
            trace_id: Distributed trace ID
            span_id: Span ID
            parent_span_id: Parent span ID
            context: Layer-specific context

        Returns:
            ArgusSignal protobuf message
        """
        signal_id = SignalBuilder._ulid()
        trace_id = trace_id or str(uuid.uuid4())
        span_id = span_id or str(uuid.uuid4())[:8]

        timestamp = Timestamp()
        timestamp.FromNanoseconds(unique_time_ns())

        signal = signal_pb2.ArgusSignal(
            signal_id=signal_id,
            trace_id=to_text(trace_id),
            span_id=to_text(span_id),
            parent_span_id=to_text(parent_span_id or ""),
            layer=layer,
            category=to_text(category),
            severity=severity,
            timestamp=timestamp,
            duration_ms=duration_ms or 0.0,
        )

        # Add source
        source = signal_pb2.Source(
            app_id=app_id,
            app_version=app_version,
            sdk_version=sdk_version,
            environment=environment,
            instance_id=instance_id,
        )
        signal.source.CopyFrom(source)

        # Add context if provided
        if context:
            SignalBuilder._set_context(signal, layer, context)

        return signal

    @staticmethod
    def _set_context(
        signal: signal_pb2.ArgusSignal, layer: int, context: Dict[str, Any]
    ):
        """
        Set layer-specific context on signal. What the schema of the layer has no field
        for goes into the custom attributes of L10. In other layers it is left out, as
        the server would refuse the whole signal.
        """
        if layer not in _CONTEXT_FIELDS:
            return
        target = getattr(signal, _CONTEXT_FIELDS[layer])
        target.SetInParent()
        if layer == 5:
            context = {"temperature": 0.7, "top_p": 1.0, **context}
        for name, value in context.items():
            if value is None:
                continue
            try:
                fits = SignalBuilder._set_field(target, name, value)
            except Exception:
                fits = False
            if not fits and (layer, name) not in _reported_fields and len(_reported_fields) < 100:
                _reported_fields.add((layer, name))
                logger.warning("Argus: context field %.100r does not fit layer %d and is left out", name, layer)

    @staticmethod
    def _set_field(target, name: str, value: Any) -> bool:
        fields = target.DESCRIPTOR.fields_by_name
        if name == "error":
            name = next((field for field in _ERROR_FIELDS if field in fields), name)
        field = fields.get(name)
        if field is None:
            if "custom_attributes" in fields:
                target.custom_attributes[to_text(name)] = to_text(value)
                return True
            return name in ("error", "error_type")  # the severity tells about those
        current = getattr(target, name)
        if field.message_type is not None and field.message_type.GetOptions().map_entry:
            for key, item in value.items():
                current[to_text(key)] = to_text(item)
        elif field.message_type is not None:
            for item in value if hasattr(current, "add") else [value]:
                message = current.add() if hasattr(current, "add") else current
                message.SetInParent()
                for key, part in item.items():
                    SignalBuilder._set_field(message, key, part)
        elif hasattr(current, "extend"):
            current.extend([to_text(v) for v in value] if field.type == field.TYPE_STRING else value)
        else:
            setattr(target, name, to_text(value) if field.type == field.TYPE_STRING else value)
        return True

    @staticmethod
    def _ulid() -> str:
        """Generate a ULID-like unique ID"""
        timestamp_ms = int(time.time() * 1000)
        random_part = uuid.uuid4().hex[:12].upper()
        return f"{timestamp_ms:010d}{random_part}"
