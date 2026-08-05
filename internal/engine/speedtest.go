package engine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

// CloudflareSpeedTest measures real-world throughput against Cloudflare's
// public speed-test backend (speed.cloudflare.com/__down), which is
// explicitly designed to be hit repeatedly by exactly this kind of
// lightweight probe — unlike scraping a random file host, which would be
// both unreliable and inconsiderate to hammer periodically across every
// installed user.
type CloudflareSpeedTest struct {
	Client *http.Client

	// BaseURL defaults to Cloudflare's endpoint; overridable for tests and
	// for the self-hosted fallback mentioned in the plan if Cloudflare's
	// endpoint is ever unreachable or rate-limits background probes.
	BaseURL string
}

const cloudflareSpeedTestURL = "https://speed.cloudflare.com/__down"

// warmupBytes/escalatedBytes match the plan: a small warm-up to gauge rough
// speed without wasting time on a slow/dead link, then a larger payload if
// the link looks fast enough to be worth measuring more precisely.
const (
	warmupBytes    = 1_000_000  // 1MB
	escalatedBytes = 10_000_000 // 10MB
	// fastEnoughToEscalateMbps: if the warm-up alone implies at least this
	// much throughput, run the larger payload too and take the max of the
	// two (per plan) rather than trusting a single short sample.
	fastEnoughToEscalateMbps = 20.0
	// slowStartSkip is discarded from the front of each sample to null out
	// TCP slow-start ramp-up, so short probes aren't skewed low.
	slowStartSkip = 750 * time.Millisecond
)

// NewCloudflareSpeedTest returns a ready-to-use probe with sane HTTP client
// timeouts. budget (passed per-call to Measure) bounds total wall time;
// this client-level timeout is just a hard backstop.
func NewCloudflareSpeedTest() *CloudflareSpeedTest {
	return &CloudflareSpeedTest{
		Client:  &http.Client{Timeout: 15 * time.Second},
		BaseURL: cloudflareSpeedTestURL,
	}
}

// Measure downloads a small fixed-size payload and returns the throughput
// in Mbps, discarding the initial slow-start window. budget bounds the
// total time spent (across both the warm-up and, if attempted, the
// escalated larger payload).
func (c *CloudflareSpeedTest) Measure(ctx context.Context, budget time.Duration) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	warm, err := c.timedDownload(ctx, warmupBytes)
	if err != nil {
		return 0, fmt.Errorf("warm-up probe: %w", err)
	}

	best := warm
	if warm >= fastEnoughToEscalateMbps {
		if big, err := c.timedDownload(ctx, escalatedBytes); err == nil && big > best {
			best = big
		}
		// A failed/timed-out escalation isn't fatal — we already have a
		// usable warm-up measurement.
	}
	return best, nil
}

// timedDownload fetches n bytes from BaseURL and returns Mbps computed over
// the portion of the transfer after slowStartSkip has elapsed, so a short
// probe isn't skewed low by TCP's initial ramp-up.
func (c *CloudflareSpeedTest) timedDownload(ctx context.Context, n int) (float64, error) {
	url := fmt.Sprintf("%s?bytes=%d", c.BaseURL, n)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}

	start := time.Now()
	resp, err := c.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	const chunk = 32 * 1024
	buf := make([]byte, chunk)
	var total int64
	var windowStart time.Time
	var windowBytes int64

	for {
		nRead, rErr := resp.Body.Read(buf)
		if nRead > 0 {
			total += int64(nRead)
			now := time.Now()
			if now.Sub(start) >= slowStartSkip {
				if windowStart.IsZero() {
					windowStart = now
				}
				windowBytes += int64(nRead)
			}
		}
		if rErr == io.EOF {
			break
		}
		if rErr != nil {
			return 0, rErr
		}
	}

	elapsed := time.Since(start)
	if elapsed < slowStartSkip || windowStart.IsZero() {
		// Transfer finished before slow start even elapsed (tiny payload
		// or extremely fast link) — fall back to the full transfer window
		// rather than reporting zero.
		return mbps(total, elapsed), nil
	}
	return mbps(windowBytes, time.Since(windowStart)), nil
}

func mbps(bytes int64, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 0
	}
	bits := float64(bytes) * 8
	return bits / elapsed.Seconds() / 1_000_000
}
