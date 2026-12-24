package pipeline

import (
	"context"
	"errors"
	"fmt"
	"sync"

	v1 "github.com/argusxdr/argus/gen/go/argus/v1"
	"go.uber.org/zap"
)

// Processor is the interface that all pipeline stages must implement.
// Each processor receives a signal, performs its operation, and returns the modified signal.
// If a processor encounters an error or wishes to skip a signal, it returns (nil, error).
// Processors must not modify the input signal; if changes are needed, return a new instance.
type Processor interface {
	// Process applies the processor's logic to a signal.
	// Returns the (possibly modified) signal and nil on success.
	// Returns (nil, error) if validation/processing fails; the signal is skipped.
	// Returning (nil, nil) is treated as a normal skip (e.g., for filtering).
	Process(ctx context.Context, sig *v1.ArgusSignal) (*v1.ArgusSignal, error)

	// Name returns the processor's name for logging and metrics.
	Name() string
}

// ErrPipelineFull is returned by Chain.Enqueue when the input channel is at capacity.
var ErrPipelineFull = errors.New("pipeline input channel full")

// ErrChainShutdown is returned when attempting to enqueue after shutdown.
var ErrChainShutdown = errors.New("pipeline chain is shutdown")

// Chain orchestrates a sequence of Processors, feeding signals through them serially.
// It manages buffered channels between the caller and the first processor, and from the last
// processor to the caller's output channel. Backpressure naturally propagates: if downstream
// processors are slow, channels fill and block upstream processing.
//
// Call SetLogger before Start. Every other method may be called from any goroutine.
//
// A signal accepted by Enqueue is delivered on Results unless a processor drops it, the Start
// context is cancelled, or a Shutdown deadline passes first. The last two abandon signals; the
// worker logs how many, and Shutdown returns an error.
type Chain struct {
	processors []Processor
	inputCh    chan *v1.ArgusSignal // never closed; stopping marks the end of input
	outputCh   chan *v1.ArgusSignal // closed by the worker when it ends
	logger     *zap.Logger

	// mu makes "check shutdown, then send" in Enqueue atomic with respect to stopAccepting:
	// once stopping is closed, nothing more can enter inputCh.
	mu       sync.RWMutex
	shutdown bool               // new signals are refused
	cancel   context.CancelFunc // stops the worker without draining; nil until it is launched
	stopping chan struct{}      // closed when shutdown becomes true
	finished chan struct{}      // closed last by the worker

	stopErr error // set by the worker if it abandoned signals; read only after finished
}

// NewChain creates a new processor chain with the given sequence of processors.
// Buffer size defaults to 1000 signals per channel (tunable via config).
// Processors execute in order; output of one becomes input to the next.
func NewChain(processors ...Processor) *Chain {
	return NewChainWithBufferSize(1000, processors...)
}

// NewChainWithBufferSize creates a new processor chain with a custom buffer size.
func NewChainWithBufferSize(bufferSize int, processors ...Processor) *Chain {
	if len(processors) == 0 {
		// Allow empty chain (will just pass signals through)
	}
	return &Chain{
		processors: processors,
		inputCh:    make(chan *v1.ArgusSignal, bufferSize),
		outputCh:   make(chan *v1.ArgusSignal, bufferSize),
		logger:     zap.L(),
		stopping:   make(chan struct{}),
		finished:   make(chan struct{}),
	}
}

// SetLogger sets the logger for the chain (optional; defaults to zap.L()).
func (c *Chain) SetLogger(logger *zap.Logger) {
	if logger != nil {
		c.logger = logger
	}
}

// Start launches the worker goroutine, which feeds each signal through the processors in order
// and sends the survivors to Results. Calls after the first, or after Shutdown, do nothing.
// Cancelling ctx stops the worker promptly and abandons undelivered signals; use Shutdown to
// stop without losing any.
func (c *Chain) Start(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.launch(ctx)
}

// launch starts the worker unless it was started before. The caller holds mu.
func (c *Chain) launch(ctx context.Context) {
	if c.cancel != nil {
		return
	}
	ctx, c.cancel = context.WithCancel(ctx)
	go c.run(ctx, c.cancel)
}

// run is the worker. It ends when the input is finished and drained, or when ctx ends.
func (c *Chain) run(ctx context.Context, cancel context.CancelFunc) {
	defer close(c.finished)
	defer close(c.outputCh)
	defer cancel()

	abandoned := 0
	for {
		sig, ok := c.next(ctx)
		if !ok {
			break
		}
		if !c.processSignal(ctx, sig) {
			abandoned++
		}
	}

	// After a cancelled ctx, signals may still be queued and Enqueue may still be accepting.
	c.stopAccepting()
	abandoned += len(c.inputCh)
	if abandoned > 0 {
		c.stopErr = fmt.Errorf("pipeline stopped with %d accepted signals undelivered: %w", abandoned, ctx.Err())
		c.logger.Warn("pipeline stopped before delivering all accepted signals",
			zap.Int("abandoned", abandoned),
		)
	}
}

// next returns the next queued signal, or false when the worker should end.
func (c *Chain) next(ctx context.Context) (*v1.ArgusSignal, bool) {
	if ctx.Err() != nil {
		return nil, false // checked first: select picks at random when input is ready too
	}
	select {
	case sig, ok := <-c.inputCh:
		return sig, ok
	case <-ctx.Done():
		return nil, false
	case <-c.stopping:
		select {
		case sig, ok := <-c.inputCh:
			return sig, ok
		default:
			return nil, false
		}
	}
}

// stopAccepting makes Enqueue refuse new signals from now on.
func (c *Chain) stopAccepting() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.shutdown {
		c.shutdown = true
		close(c.stopping)
	}
}

// processSignal feeds a single signal through the entire processor chain.
// If any processor returns an error or filters the signal, it is not forwarded.
// Otherwise it is sent to outputCh, waiting for room if necessary.
// Returns false if the signal was abandoned because ctx ended.
func (c *Chain) processSignal(ctx context.Context, sig *v1.ArgusSignal) bool {
	if sig == nil {
		return true // Skip nil signals
	}

	current := sig
	var err error

	// Feed through each processor in order
	for _, proc := range c.processors {
		current, err = proc.Process(ctx, current)
		if err != nil {
			if ctx.Err() != nil {
				return false // interrupted, not rejected
			}
			// Processor returned an error; log and skip this signal
			c.logger.Error("processor failed",
				zap.String("signal_id", sig.SignalId),
				zap.String("processor", proc.Name()),
				zap.Error(err),
			)
			return true
		}
		if current == nil {
			return true // Processor filtered the signal (returned nil, nil)
		}
	}

	// Try without ctx first, so a finished signal is not dropped while there is room.
	select {
	case c.outputCh <- current:
		return true
	default:
	}
	select {
	case c.outputCh <- current:
		return true
	case <-ctx.Done():
		return false
	}
}

// Enqueue attempts to add a signal to the pipeline for processing.
// Non-blocking: returns immediately with an error if the input channel is full.
// Returns ErrPipelineFull if the buffer is at capacity.
// Returns ErrChainShutdown if Shutdown() has been called or the worker has ended.
func (c *Chain) Enqueue(sig *v1.ArgusSignal) error {
	// The send below never blocks, so the lock is only held briefly.
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.shutdown {
		return ErrChainShutdown
	}

	if sig == nil {
		return errors.New("signal cannot be nil")
	}

	select {
	case c.inputCh <- sig:
		return nil
	default:
		return ErrPipelineFull
	}
}

// Results returns a read-only channel for receiving processed signals.
// The channel is closed when the worker ends; results buffered by then stay readable.
func (c *Chain) Results() <-chan *v1.ArgusSignal {
	return c.outputCh
}

// InputDepth returns the current number of signals waiting in the input buffer.
// Useful for monitoring backpressure.
func (c *Chain) InputDepth() int {
	return len(c.inputCh)
}

// OutputDepth returns the current number of signals waiting in the output buffer.
func (c *Chain) OutputDepth() int {
	return len(c.outputCh)
}

// Shutdown refuses new signals and waits for the worker to finish the accepted ones.
// It does not read Results: keep reading, or have room in the output buffer for what is left.
// If the chain was never started, Shutdown runs the worker itself to drain queued signals.
//
// A nil return means the worker has ended and no accepted signal was abandoned.
// If ctx ends first, Shutdown stops the worker, abandoning the rest, and returns the wrapped
// ctx error without waiting further. Safe to call repeatedly and concurrently; the first
// deadline to pass stops the worker for every caller.
func (c *Chain) Shutdown(ctx context.Context) error {
	c.stopAccepting()
	c.Start(ctx)

	select {
	case <-c.finished:
		return c.stopErr
	case <-ctx.Done():
	}

	select {
	case <-c.finished: // both were ready
		return c.stopErr
	default:
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	c.cancel()
	return fmt.Errorf("shutdown timeout: %w", ctx.Err())
}
