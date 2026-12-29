// Package record keeps the gateway's durable history in SQLite: one row per
// request and one per unit state change. Rows are handed to a buffered channel
// and written in batches by a single goroutine, so a request never waits on
// the database. Prompt and response bodies are never recorded.
package record

import "time"

// Status is how a request ended.
type Status string

const (
	Completed Status = "completed" // the client got the engine's whole answer
	Failed    Status = "failed"    // rejected, or the unit or engine reported an error
	Cancelled Status = "cancelled" // the client went away first
	TimedOut  Status = "timed_out" // the cold-start or request limit was reached
)

// Request is the history of one client request. Zero times and nil or zero
// numbers mean "never happened" or "not known" and are stored as NULL.
type Request struct {
	ID             string
	KeyLabel       string // identifies the gateway key without revealing it
	Model          string // primary model name; empty if the request named none we serve
	RequestedModel string // the name or alias the client sent
	Unit           string
	WorkerID       string
	Format         string // openai or anthropic
	Path           string
	Stream         bool
	ColdStart      bool // the request had to wait for the unit to start

	ReceivedAt  time.Time
	ForwardedAt time.Time // when it was last sent to the unit
	FirstByteAt time.Time // first byte of the engine's answer
	FinishedAt  time.Time

	HTTPStatus        int    // what the client saw; a stream can fail after a 200
	InputTokens       *int64 // the whole prompt, including cached tokens
	CachedInputTokens *int64
	OutputTokens      *int64

	Status Status
	Error  string
}

// UnitEvent is one change of a unit's state or worker, as the gateway saw it.
type UnitEvent struct {
	Unit     string
	WorkerID string
	From     string // empty for the first event since the gateway started
	To       string // waking, an agent phase, or timed_out
	At       time.Time
	Detail   string
}

// Recorder accepts history. Its methods must not block.
type Recorder interface {
	Request(Request)
	UnitEvent(UnitEvent)
}

// Discard is a Recorder that keeps nothing.
type Discard struct{}

// Request implements Recorder.
func (Discard) Request(Request) {}

// UnitEvent implements Recorder.
func (Discard) UnitEvent(UnitEvent) {}
