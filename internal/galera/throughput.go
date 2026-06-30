package galera

import (
	"context"
	"fmt"
	"time"
)

// Sample is one point of the seqno/byte counters on a node.
//
// Cluster-wide writeset bytes through this node = ReplicatedBytes (originated
// here) + ReceivedBytes (originated elsewhere). Either alone undercounts, so we
// track both and sum them for any byte rate / delta.
type Sample struct {
	At              time.Time `json:"at"`
	LastCommitted   int64     `json:"lastCommitted"`
	ReplicatedBytes int64     `json:"replicatedBytes"`
	ReceivedBytes   int64     `json:"receivedBytes"`
	Replicated      int64     `json:"replicated"` // writeset count
}

// TotalBytes is the cluster-wide writeset bytes seen at this node.
func (s Sample) TotalBytes() int64 { return s.ReplicatedBytes + s.ReceivedBytes }

// Throughput is the write rate derived from two samples.
type Throughput struct {
	Node          string  `json:"node"`
	WindowSeconds float64 `json:"windowSeconds"`

	// Raw window totals (shown as-is, not folded into a single derived number).
	DeltaSeqno int64 `json:"deltaSeqno"`
	DeltaBytes int64 `json:"deltaBytes"`

	SeqnoPerSec    float64 `json:"seqnoPerSec"`
	SeqnoPerHour   float64 `json:"seqnoPerHour"`
	BytesPerSec    float64 `json:"bytesPerSec"`
	BytesPerHour   float64 `json:"bytesPerHour"`
	BytesPerSeqno  float64 `json:"bytesPerSeqno"`  // avg writeset size over the window
	WritesetsDelta int64   `json:"writesetsDelta"` // wsrep_replicated delta
}

// sampleNode reads the throughput counters from a node.
func (c *Client) sampleNode(ctx context.Context, node string) (Sample, error) {
	db, err := c.DB(node)
	if err != nil {
		return Sample{}, err
	}
	st, err := loadStatusVars(ctx, db)
	if err != nil {
		return Sample{}, err
	}
	return Sample{
		At:              time.Now(),
		LastCommitted:   atoi64Safe(st["wsrep_last_committed"]),
		ReplicatedBytes: atoi64Safe(st["wsrep_replicated_bytes"]),
		ReceivedBytes:   atoi64Safe(st["wsrep_received_bytes"]),
		Replicated:      atoi64Safe(st["wsrep_replicated"]),
	}, nil
}

// Sample reads the current seqno/byte counters from a node (exported wrapper
// for the continuous write-load monitor).
func (c *Client) Sample(ctx context.Context, node string) (Sample, error) {
	return c.sampleNode(ctx, node)
}

// RateBetween computes throughput between two samples.
func RateBetween(node string, a, b Sample) Throughput {
	secs := b.At.Sub(a.At).Seconds()
	t := Throughput{Node: node, WindowSeconds: secs}
	if secs <= 0 {
		return t
	}
	t.DeltaSeqno = b.LastCommitted - a.LastCommitted
	t.DeltaBytes = b.TotalBytes() - a.TotalBytes()
	dSeq := float64(t.DeltaSeqno)
	dBytes := float64(t.DeltaBytes)
	t.WritesetsDelta = b.Replicated - a.Replicated

	t.SeqnoPerSec = dSeq / secs
	t.SeqnoPerHour = t.SeqnoPerSec * 3600
	t.BytesPerSec = dBytes / secs
	t.BytesPerHour = t.BytesPerSec * 3600
	if dSeq > 0 {
		t.BytesPerSeqno = dBytes / dSeq
	}
	return t
}

// MeasureThroughput samples a node, waits `window`, samples again. It honours
// ctx cancellation while waiting.
func (c *Client) MeasureThroughput(ctx context.Context, node string, window time.Duration) (Throughput, error) {
	a, err := c.sampleNode(ctx, node)
	if err != nil {
		return Throughput{}, fmt.Errorf("first sample: %w", err)
	}
	select {
	case <-ctx.Done():
		return Throughput{}, ctx.Err()
	case <-time.After(window):
	}
	b, err := c.sampleNode(ctx, node)
	if err != nil {
		return Throughput{}, fmt.Errorf("second sample: %w", err)
	}
	return RateBetween(node, a, b), nil
}

// MaxOutageForIST estimates how long a node can stay down before it drops out of
// the donor's IST window at the current write rate.
//
//	time = headroom_bytes / bytes_per_hour
//
// Returns 0 when the rate is non-positive (cannot project).
func MaxOutageForIST(headroomBytes int64, bytesPerHour float64) time.Duration {
	if bytesPerHour <= 0 || headroomBytes <= 0 {
		return 0
	}
	hours := float64(headroomBytes) / bytesPerHour
	return time.Duration(hours * float64(time.Hour))
}
