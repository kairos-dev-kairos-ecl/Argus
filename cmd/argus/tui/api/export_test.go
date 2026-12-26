package api

import "time"

// SetTiming makes streams of the client quick.
func (c *Client) SetTiming(firstDelay, maxDelay, stable time.Duration) {
	c.timing = streamTiming{firstDelay, maxDelay, stable, 5 * time.Second, 5 * time.Millisecond}
}
