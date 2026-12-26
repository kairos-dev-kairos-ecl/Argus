"""
Sender — brings signals to the server in the background

Signals wait in a bounded buffer. A thread of the client encodes them, sends them in
batches and keeps them until the server has answered. Nothing here raises into the
application or lets it wait for the network.
"""

import asyncio
import atexit
import ipaddress
import itertools
import json
import logging
import os
import random
import socket
import threading
import time
import weakref
from collections import deque
from concurrent.futures import Future
from concurrent.futures import TimeoutError as FutureTimeoutError
from email.utils import parsedate_to_datetime
from typing import Any, Dict, Optional
from urllib.parse import urlsplit

import httpx
from google.protobuf.json_format import MessageToDict

from .buffer import BufferStats
from .gen.argus.v1 import signal_pb2

logger = logging.getLogger(__name__)

# Seconds to wait after the first failure. Each failure in a row doubles it
FIRST_WAIT = 1.0
LONGEST_WAIT = 60.0
# The server can ask for more, up to this
LONGEST_RETRY_AFTER = 3600.0

# The server takes 4 MB in one request, so a larger signal can never arrive. A batch
# stays below 1 MB, which is what many proxies allow
MAX_SIGNAL_BYTES = (4 << 20) - 2
MAX_BATCH_BYTES = 900_000
# How much the buffer can take, however many signals that is
MAX_BUFFER_BYTES = 32 << 20

# 502 and 504 come from a proxy that cannot reach the server
TEMPORARY = (429, 502, 503, 504)
# In the answer for a single signal of a batch
NO_ROOM = "queue full"

LOG_EVERY = 60.0


class Item:
    """A signal that waits. Only the thread turns it into JSON, as that can take long."""
    __slots__ = ("data", "size", "signal_id", "app_id", "body")

    def __init__(self, data: bytes):
        self.data = data  # the message as bytes, so that the caller cannot change it
        self.size = len(data)
        self.signal_id = ""
        self.app_id = ""
        self.body = b""


def check_target(base_url: str, api_key: Optional[str]) -> Optional[str]:
    """
    Report settings that cannot work or are not safe. Returns the key to use.
    """
    try:
        url = urlsplit(base_url)
        url.port  # raises if it is not a number
        valid = url.scheme in ("http", "https") and bool(url.hostname)
    except ValueError:
        valid = False
    if not valid:
        logger.error("Argus: base_url must be like https://argus.example.com. No signals can be sent")

    key = (api_key or "").strip()
    if not key:
        return None
    if not all("!" <= c <= "~" for c in key):
        logger.error("Argus: api_key has characters that no key has. It is not used")
        return None
    if valid and url.scheme == "http" and not _is_local(url.hostname):
        logger.warning("Argus: the API key goes over plain http to %s, where others can read it. Use https", url.hostname)
    return key


def _is_local(host: str) -> bool:
    if host == "localhost" or host.endswith(".localhost"):
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


def wait_before_retry(failures: int, asked: Optional[float]) -> float:
    """Seconds to wait after so many failures in a row, if the server asked for `asked`."""
    wait = min(LONGEST_WAIT, FIRST_WAIT * 2 ** min(failures - 1, 30)) * random.uniform(0.5, 1)
    if asked is not None:
        # A little more, or all clients would come back at the same time
        wait = max(wait, min(asked, LONGEST_RETRY_AFTER) * random.uniform(1.01, 1.25))
    return wait


def retry_after(header: Optional[str], body: str) -> Optional[float]:
    """The seconds from a Retry-After header or, without one, from the body."""
    value: Any = header
    if not value:
        value = _json_object(body).get("retry_after")
    try:
        seconds = float(value)
    except (TypeError, ValueError, OverflowError):
        try:
            seconds = parsedate_to_datetime(value).timestamp() - time.time()
        except Exception:
            return None
    return seconds if 0 <= seconds < float("inf") else None


def _json_object(body: str) -> Dict[str, Any]:
    try:
        value = json.loads(body)
    except (TypeError, ValueError, RecursionError):
        return {}
    return value if isinstance(value, dict) else {}


class _Loop(asyncio.SelectorEventLoop):
    """
    Looks names up in its own thread. asyncio uses a pool of threads for that, which takes
    no more work when the program ends and the last signals are sent.
    """

    async def getaddrinfo(self, host, port, *, family=0, type=0, proto=0, flags=0):
        return socket.getaddrinfo(host, port, family, type, proto, flags)


class _NoHttp(Exception):
    """httpx cannot start, for example without certificates. Trying again does not help."""


class Sender:
    """
    Sends signals from a thread of its own, which starts with the first signal.

    The thread has the HTTP client and an event loop that no one else uses. So signals
    can come from any thread, with or without a loop, and loops can come and go.
    """

    def __init__(
        self,
        base_url: str,
        api_key: Optional[str],
        app_id: Optional[str],
        timeout: Optional[float],
        buffer_size: int,
        batch_size: int,
        flush_interval: float,
        close_timeout: float,
    ):
        self.url = f"{base_url}/v1/signals"
        self.app_id = app_id
        self.timeout = timeout
        self.buffer_size = buffer_size
        self.batch_size = max(1, batch_size)
        self.flush_interval = flush_interval
        self.close_timeout = close_timeout
        self._key = api_key
        self._closing = False
        self._reset()
        _senders.add(self)

    def _reset(self) -> None:
        # Guards what follows up to _onces. A signal handler can emit while the same thread
        # is in here, so it has to be reentrant
        self._lock = threading.RLock()
        self._items: deque = deque()  # those that the thread has not taken yet
        self._count = 0  # with those that it has taken
        self._bytes = 0
        self._taken = 0
        self._settled = 0
        self._dropped = 0
        self._abandoned = False
        self._ended = False
        self._flushes: list = []  # (number of settled signals to wait for, future)
        self._ends: list = []  # futures that wait for the end of the thread
        self._onces: set = set()  # futures of send_once
        self._last_flush: Optional[float] = None
        self._logged: Dict[Any, float] = {}

        self.thread: Optional[threading.Thread] = None
        self._loop: Optional[_Loop] = None
        # Only for the thread
        self._http: Optional[httpx.AsyncClient] = None
        self._task: Optional[asyncio.Task] = None
        self._tasks: set = set()
        self._more = asyncio.Event()  # there are signals, or the sender closes
        self._now = asyncio.Event()  # do not wait for more signals
        self._close_now = asyncio.Event()

    # For the application. Nothing here waits for the network, apart from the waiting functions

    def add(self, item: Item) -> bool:
        """Take a signal. Returns False if it is dropped."""
        if len(item.data) > MAX_SIGNAL_BYTES:
            self._drop_large()
            return False
        with self._lock:
            problem = None
            if self._closing:
                problem = "the client is closed"
            elif self._count >= self.buffer_size or self._bytes + item.size > MAX_BUFFER_BYTES:
                problem = "the buffer is full"
            elif not self._start():
                problem = "no thread can be started"
            else:
                self._items.append(item)
                self._count += 1
                self._bytes += item.size
                self._taken += 1
        if problem:
            self.drop(problem, "Argus: %s, new signals are dropped" % problem)
            return False
        self._tell(self._wake)
        return True

    @property
    def closing(self) -> bool:
        return self._closing

    def drop(self, key: str, message: str) -> None:
        self._count_dropped(1)
        self._log(key, logging.WARNING, message)

    def stats(self) -> BufferStats:
        with self._lock:
            return BufferStats(
                total_emitted=self._taken,
                total_dropped=self._dropped,
                buffer_size=self._count,
                last_flush=self._last_flush,
            )

    async def flush(self, timeout: Optional[float]) -> bool:
        """Wait until the server has answered for all signals taken so far."""
        return await self._wait(self._flushed(), timeout)

    def flush_sync(self, timeout: Optional[float]) -> bool:
        return self._wait_sync(self._flushed(), timeout)

    async def close(self, timeout: Optional[float] = None) -> None:
        """Send what is left, for a limited time."""
        closed = self._begin_close()
        try:
            if await self._wait(closed, self.close_timeout if timeout is None else timeout):
                return
        except BaseException:
            self.abandon()
            raise
        self.abandon()
        await self._wait(self._begin_close(), 0.5)  # so that the connection is closed

    def close_sync(self, timeout: Optional[float] = None) -> None:
        closed = self._begin_close()
        if not self._wait_sync(closed, self.close_timeout if timeout is None else timeout):
            self.abandon()
            self._wait_sync(self._begin_close(), 0.5)

    def release(self) -> None:
        """Close without waiting. The garbage collector calls this at any time, so it takes no lock."""
        self._tell(self._released)

    def abandon(self, when: str = "before the client was closed") -> None:
        """Give up what still waits, and end the thread."""
        with self._lock:
            lost = self._count
            self._items.clear()
            self._count = self._bytes = 0
            self._dropped += lost
            self._closing = self._abandoned = True
        self._tell(self._cancel)
        if lost:
            logger.warning("Argus: %d signals are lost, they could not be sent %s", lost, when)

    async def send_once(self, item: Item) -> bool:
        """Send a signal at once and wait for the answer. It is not kept."""
        answer: Future = Future()
        with self._lock:
            ready = not self._closing and self._start()
            if ready:
                self._onces.add(answer)
        if not ready:
            self.drop("the client is closed", "Argus: the client is closed, new signals are dropped")
            return False
        self._tell(self._begin_once, item, answer)
        return await self._wait(answer, None)

    def after_fork(self) -> None:
        """In the child: the thread is not here, and the parent sends what waits."""
        if self.thread:
            # Never freed: cleaning them up would disturb the parent, which shares their files
            _inherited.append((self._loop, self._task, self._tasks, self._http, self.thread))
        self._reset()

    def _start(self) -> bool:
        """Start the thread if there is none. Needs the lock."""
        if self.thread:
            return True
        loop = None
        try:
            loop = _Loop()
            thread = threading.Thread(target=self._work, args=(loop,), name="argus-sender", daemon=True)
            self._loop = loop
            thread.start()
        except (RuntimeError, OSError):  # at a limit of the system, or at the end of the program
            self._loop = None
            if loop:
                loop.close()
            return False
        self.thread = thread
        # Each time, as a child of multiprocessing starts without those of its parent
        atexit.unregister(_at_exit)
        atexit.register(_at_exit)
        return True

    def _tell(self, function: Any, *args: Any) -> None:
        """Let the thread call function."""
        loop = self._loop
        if loop:
            try:
                loop.call_soon_threadsafe(function, *args)
            except RuntimeError:  # it has ended
                pass

    def _flushed(self) -> Future:
        future: Future = Future()
        with self._lock:
            target = self._taken
            if self._settled >= target or self._ended:
                future.set_result(self._settled >= target)
                return future
            self._flushes.append((target, future))
        self._tell(self._now.set)
        return future

    def _begin_close(self) -> Future:
        future: Future = Future()
        with self._lock:
            self._closing = True
            if not self.thread or self._ended:
                future.set_result(True)
                return future
            self._ends.append(future)
        self._tell(self._hurry)
        return future

    async def _wait(self, future: Future, timeout: Optional[float]) -> bool:
        try:
            return await asyncio.wait_for(asyncio.wrap_future(future), timeout)
        except asyncio.TimeoutError:
            return False
        finally:
            self._forget(future)

    def _wait_sync(self, future: Future, timeout: Optional[float]) -> bool:
        try:
            return future.result(timeout)
        except FutureTimeoutError:
            return False
        finally:
            self._forget(future)

    def _forget(self, future: Future) -> None:
        with self._lock:
            self._flushes = [entry for entry in self._flushes if entry[1] is not future]
            self._ends = [other for other in self._ends if other is not future]
            self._onces.discard(future)

    def _count_dropped(self, count: int) -> None:
        with self._lock:
            self._dropped += count

    # The thread

    def _work(self, loop: _Loop) -> None:
        try:
            self._task = loop.create_task(self._run())
            loop.run_until_complete(self._task)
        except asyncio.CancelledError:
            pass
        except BaseException as e:
            logger.error("Argus: sending has ended by a fault of the SDK (%s)", type(e).__name__)
            self.abandon()
        try:
            loop.run_until_complete(self._clean_up())
        except BaseException:
            pass  # nothing is left to be sent
        with self._lock:
            self._ended = True
            settled = self._settled
            flushes, ends, onces = self._flushes, self._ends, self._onces
            self._flushes, self._ends, self._onces = [], [], set()
        loop.close()
        for target, future in flushes:
            _resolve(future, settled >= target)
        for future in onces:
            _resolve(future, False)
        for future in ends:
            _resolve(future, True)

    async def _clean_up(self) -> None:
        others = asyncio.all_tasks() - {asyncio.current_task()}
        for task in others:
            task.cancel()
        if others:
            await asyncio.wait(others, timeout=1)
        if self._http:
            await asyncio.wait_for(self._http.aclose(), 1)

    def _wake(self) -> None:
        self._more.set()
        if len(self._items) >= self.batch_size:
            self._now.set()

    def _hurry(self) -> None:
        for event in (self._more, self._now, self._close_now):
            event.set()

    def _released(self) -> None:
        self._closing = True
        self._hurry()
        asyncio.get_running_loop().call_later(self.close_timeout, self.abandon)

    def _cancel(self) -> None:
        if self._task:
            self._task.cancel()

    async def _run(self) -> None:
        failures = 0
        while True:
            if not self._items:
                if self._closing:
                    if self._tasks:
                        await asyncio.wait(self._tasks)
                    return
                self._more.clear()
                await self._more.wait()
                continue
            if self.flush_interval > 0:
                await self._gather()
            taken, batch = self._next_batch()
            while batch:
                try:
                    batch, wait = await self._send(batch, failures + 1)
                except Exception as e:  # a fault of ours must not end the thread
                    self._refused(batch, "unexpected %s" % type(e).__name__)
                    batch = []
                if batch:
                    failures += 1
                    await self._pause(*wait)
                else:
                    failures = 0
            self._settle(taken)

    async def _gather(self) -> None:
        """Wait for a full batch, for flush_interval at most."""
        self._now.clear()
        if len(self._items) < self.batch_size and not self._flushes and not self._closing:
            await self._happens(self._now, self.flush_interval)

    async def _pause(self, seconds: float, asked: bool) -> None:
        """Wait after a failure. Closing ends it once, unless the server asked for the wait."""
        if asked:
            await asyncio.sleep(seconds)
        elif await self._happens(self._close_now, seconds):
            self._close_now.clear()

    @staticmethod
    async def _happens(event: asyncio.Event, seconds: float) -> bool:
        try:
            await asyncio.wait_for(event.wait(), seconds)
            return True
        except asyncio.TimeoutError:
            return False

    def _next_batch(self) -> tuple:
        """
        Takes the next signals, all of one app: the server refuses a whole request if one
        signal in it names another app than the key is for. Returns all that were taken,
        and those of them that can be sent.
        """
        taken: list = []
        batch: list = []
        size = 0
        with self._lock:
            waiting = list(itertools.islice(self._items, self.batch_size))
        for item in waiting:
            if item.body or self._encode(item):
                size += len(item.body) + 1
                if batch and (size > MAX_BATCH_BYTES or item.app_id != batch[0].app_id):
                    break
                batch.append(item)
            taken.append(item)
        with self._lock:
            if self._abandoned:
                return [], []
            for _ in taken:
                self._items.popleft()
        return taken, batch

    def _encode(self, item: Item) -> bool:
        try:
            message = MessageToDict(signal_pb2.ArgusSignal.FromString(item.data))
            source = message.setdefault("source", {})
            if self.app_id:
                source.setdefault("appId", self.app_id)
            body = json.dumps(message, separators=(",", ":")).encode()
        except Exception as e:
            self.drop("build", f"Argus: a signal could not be encoded ({type(e).__name__}) and is dropped")
            return False
        if len(body) > MAX_SIGNAL_BYTES:
            self._drop_large()
            return False
        item.signal_id, item.app_id, item.body = message.get("signalId", ""), source.get("appId", ""), body
        item.data = b""
        return True

    def _drop_large(self) -> None:
        self.drop("too large", "Argus: a signal is too large for the server and is dropped")

    def _settle(self, taken: list) -> None:
        with self._lock:
            if self._abandoned:
                return
            self._count -= len(taken)
            self._bytes -= sum(item.size for item in taken)
            self._settled += len(taken)
            done = [future for target, future in self._flushes if self._settled >= target]
            self._flushes = [entry for entry in self._flushes if self._settled < entry[0]]
        for future in done:
            _resolve(future, True)

    async def _post(self, items: list) -> httpx.Response:
        if not self._http:
            try:
                # A redirect would take the key to another server
                self._http = httpx.AsyncClient(timeout=self.timeout, follow_redirects=False)
            except Exception as e:
                raise _NoHttp("%s %s" % (type(e).__name__, e)) from None
        headers = {"Content-Type": "application/json"}
        if self._key:
            headers["X-Argus-API-Key"] = self._key
        body = b"[" + b",".join(item.body for item in items) + b"]"
        # The timeout of httpx is for each read, so a slow answer could take for ever
        return await asyncio.wait_for(
            self._http.post(self.url, content=body, headers=headers), self.timeout)

    async def _send(self, batch: list, failures: int) -> tuple:
        """Returns the signals to send again, and the arguments of _pause for the time before that."""
        try:
            response = await self._post(batch)
        except Exception as e:
            if not _is_temporary(e):
                self._refused(batch, self._error(e))
                return [], None
            self._log("temporary", logging.WARNING, "Argus: the server cannot be reached (%s). "
                      "Signals are kept and sent again", self._error(e))
            return batch, (wait_before_retry(failures, None), False)
        if response.status_code in TEMPORARY:
            self._log("temporary", logging.WARNING, "Argus: the server answered %d. "
                      "Signals are kept and sent again", response.status_code)
            asked = retry_after(response.headers.get("Retry-After"), response.text)
            return batch, (wait_before_retry(failures, asked), asked is not None)
        again, _ = self._judge(batch, response)
        if again:
            self._log("temporary", logging.WARNING, "Argus: the server had no room for %d of %d signals. "
                      "These are kept and sent again", len(again), len(batch))
        return again, (wait_before_retry(failures, None), False)

    def _begin_once(self, item: Item, answer: Future) -> None:
        task = asyncio.get_running_loop().create_task(self._once(item, answer))
        self._tasks.add(task)
        task.add_done_callback(self._tasks.discard)

    async def _once(self, item: Item, answer: Future) -> None:
        accepted = False
        if self._encode(item):
            try:
                again, accepted = self._judge([item], await self._post([item]))
                if again:
                    self._refused(again, "the server has no room")
            except asyncio.CancelledError:
                self._count_dropped(1)
                raise
            except Exception as e:
                self._refused([item], self._error(e))
        _resolve(answer, accepted)

    def _judge(self, batch: list, response: httpx.Response) -> tuple:
        """
        Report what the server has refused. Returns the signals for which it had no room,
        and whether it took everything.
        """
        status = response.status_code
        if status == 207:
            errors = _json_object(response.text).get("errors")
            reasons = {}
            for error in errors if isinstance(errors, list) else []:
                index = error.get("index") if isinstance(error, dict) else None
                if isinstance(index, int) and 0 <= index < len(batch):
                    reasons[index] = self._clean(error.get("error"))
            again = [batch[i] for i, reason in reasons.items() if NO_ROOM in reason]
            refused = [(batch[i].signal_id, reason) for i, reason in reasons.items() if NO_ROOM not in reason]
            self._last_flush = time.time()
            if refused:
                self._count_dropped(len(refused))
                self._log(frozenset(reason for _, reason in refused), logging.WARNING,
                          "Argus: the server refused %d of %d signals, which are not sent again: %s",
                          len(refused), len(batch), "; ".join("%s: %s" % r for r in refused[:5]))
            return again, not reasons
        if 200 <= status < 300:
            self._last_flush = time.time()
            return [], True
        body = _json_object(response.text)
        found = [body.get("error")]
        if isinstance(body.get("errors"), list):
            found += [e.get("error") for e in body["errors"][:3] if isinstance(e, dict)]
        self._refused(batch, " ".join([str(status)] + [self._clean(r) for r in found if r]))
        return [], False

    # Reports

    def _refused(self, batch: list, reason: str) -> None:
        with self._lock:
            if not self._abandoned:  # else they are counted already
                self._dropped += len(batch)
        self._log(("refused", reason), logging.ERROR, "Argus: signals are refused and not sent again: %s. "
                  "This is reported once", reason, every=float("inf"))

    def _log(self, key: Any, level: int, message: str, *args: Any, every: float = LOG_EVERY) -> None:
        now = time.monotonic()
        last = self._logged.get(key)
        if last is not None and now - last < every:
            return
        if len(self._logged) > 100:  # reasons come from the server
            self._logged.clear()
        self._logged[key] = now
        logger.log(level, message, *args)

    def _error(self, error: Exception) -> str:
        return ("%s %s" % (type(error).__name__.strip("_"), self._clean(error))).strip()

    def _clean(self, text: Any) -> str:
        """Text from elsewhere for the log: one line, not long, without the key."""
        text = str(text)
        if self._key:
            text = text.replace(self._key, "***")
        return "".join(c if c.isprintable() else " " for c in text[:200])


def _is_temporary(error: Exception) -> bool:
    if isinstance(error, (httpx.UnsupportedProtocol, httpx.LocalProtocolError)):
        return False
    return isinstance(error, (httpx.TransportError, asyncio.TimeoutError, OSError))


def _resolve(future: Future, value: bool) -> None:
    if future.set_running_or_notify_cancel():
        future.set_result(value)


# The end of the program, and fork

_senders: weakref.WeakSet = weakref.WeakSet()
_inherited: list = []


def _all_senders() -> list:
    while True:
        try:
            return list(_senders)
        except RuntimeError:  # another thread has just added one
            pass


def _at_exit() -> None:
    """Send what is left, for the longest close_timeout at most."""
    closing = [(sender, sender._begin_close(), time.monotonic() + sender.close_timeout)
               for sender in _all_senders() if sender.thread]
    for sender, closed, end in closing:
        if not sender._wait_sync(closed, max(0.0, end - time.monotonic())):
            sender.abandon("before the program ended")
            sender._wait_sync(sender._begin_close(), 0.5)


def _after_fork() -> None:
    for sender in _all_senders():
        sender.after_fork()


if hasattr(os, "register_at_fork"):
    os.register_at_fork(after_in_child=_after_fork)
