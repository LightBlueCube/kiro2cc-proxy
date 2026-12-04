// Package conv holds the protocol-neutral conversation model shared by the
// API codecs and the gateway.
package conv

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Media is inline base64 media data (image, audio, video, PDF, or document).
type Media struct {
	Data     string
	MimeType string
}

// ToolCall is a call the assistant made.
type ToolCall struct {
	ID   string
	Name string
	// Arguments is a JSON object.
	Arguments json.RawMessage
}

// Message is one transcript entry.
type Message struct {
	Role  Role
	Text  string
	Media []Media
	// ToolCalls are the assistant's calls (RoleAssistant).
	ToolCalls []ToolCall
	// ToolCallID and ToolName identify the call a RoleTool message answers.
	ToolCallID string
	ToolName   string
	// Anchors are opaque values the client returned with an assistant
	// message (Event.Anchor of an earlier response). Codecs carry them
	// without interpreting them.
	Anchors []string
}

// ToolSpec is a client tool offered to the model.
type ToolSpec struct {
	Name        string
	Description string
	// Parameters is a JSON Schema object.
	Parameters json.RawMessage
}

// Request is one completion request.
type Request struct {
	// API names the endpoint ("chat", "responses") and Stream whether the
	// client streams; both only label records.
	API    string
	Stream bool
	Model  string
	// Effort is the requested reasoning effort ("" = default).
	Effort   string
	Messages []Message
	Tools    []ToolSpec
}

// FinishReason ends a response.
type FinishReason string

const (
	FinishStop      FinishReason = "stop"
	FinishToolCalls FinishReason = "tool_calls"
	FinishLength    FinishReason = "length"
)

// Usage is token accounting for a response.
type Usage struct {
	PromptTokens     int64
	CompletionTokens int64
	ReasoningTokens  int64
	CachedTokens     int64
}

// Event is one item of a response stream. Exactly one field group is set.
type Event struct {
	Text      string
	Reasoning string
	ToolCalls []ToolCall
	// Anchor is an opaque value the client should return with this
	// response's assistant message; it is the last event before Finish.
	Anchor string
	Usage  *Usage
	// Finish ends a successful response.
	Finish FinishReason
	// Err ends a failed response.
	Err *Error
}

// ErrorKind classifies failures for the HTTP layer.
type ErrorKind int

const (
	ErrInvalidRequest ErrorKind = iota + 1
	// ErrContextLength means the conversation exceeds the model's window.
	ErrContextLength
	ErrUnauthorized
	ErrForbidden
	ErrUnknownModel
	ErrQuota
	// ErrKeyLimit means the API key used up its own spending limit.
	ErrKeyLimit
	// ErrKeyBusy means the API key reached its concurrent request limit.
	ErrKeyBusy
	ErrOverloaded
	ErrUnavailable
	// ErrCancelled means the client disconnected or the turn was cancelled.
	ErrCancelled
	ErrUpstream
	// ErrRiskControl means Google's risk control refused the request, or
	// its system prompt was refused before. Retrying it, here or on
	// another account, only spreads the refusal.
	ErrRiskControl
)

type Error struct {
	Kind    ErrorKind
	Message string
	// RetryAfterSeconds hints when the request may succeed (0 = unknown).
	RetryAfterSeconds int
	// HTTPStatus overrides Kind's default HTTP status when > 0.
	HTTPStatus int
}

func (e *Error) Error() string { return e.Message }

// Caller is the API key a request came with.
type Caller struct {
	// KeyHash (hex SHA-256 of the key) identifies the key; sessions,
	// records, and quota use are scoped by it.
	KeyHash string
	// Name labels the key in records and logs.
	Name string
	// Models limits the key to these model ids; empty allows all.
	Models []string
	// Accounts limits the key to these account IDs; empty allows all.
	Accounts []string
	// MaxWorkers caps the key's concurrent workers (open sessions; excess
	// idle ones are closed first); nil is unlimited.
	MaxWorkers *int
	// EvictWaiting lets this key's requests evict its own oldest worker
	// waiting for tool results when worker caps are full.
	EvictWaiting bool
	// AutoRetry retries retryable errors internally instead of returning
	// them to downstream callers.
	AutoRetry bool
	// LimitTotal caps the key's whole list-price spend in USD (it never
	// resets); nil is no total limit.
	LimitTotal *float64
	// Limits caps the spend by quota group in USD; absent groups are
	// unlimited. At most one of LimitTotal and Limits is set.
	Limits map[string]float64
	// BannedAt is when the key was suspended for repeated risk-control
	// refusals (zero = not banned); BannedUntil is when a temporary ban
	// ends (zero with BannedAt set = until manually re-enabled).
	BannedAt    time.Time
	BannedUntil time.Time
}

// BanError returns a 403 risk-control error when the caller's key is currently
// suspended at now, or nil when active.
func (c Caller) BanError(now time.Time) *Error {
	if c.BannedAt.IsZero() {
		return nil
	}
	if !c.BannedUntil.IsZero() {
		if !now.Before(c.BannedUntil) {
			return nil
		}
		return &Error{
			Kind:    ErrRiskControl,
			Message: fmt.Sprintf("request rejected: this API key is suspended until %s due to repeated risk control refusals", c.BannedUntil.UTC().Format(time.RFC3339)),
		}
	}
	return &Error{
		Kind:    ErrRiskControl,
		Message: "request rejected: this API key is suspended due to repeated risk control refusals; ask the admin to re-enable it",
	}
}

// Allows reports whether the caller may use the model id.
func (c Caller) Allows(modelID string) bool {
	return len(c.Models) == 0 || slices.Contains(c.Models, modelID)
}

// AllowsAccount reports whether the caller may route to the account ID.
func (c Caller) AllowsAccount(accountID string) bool {
	return len(c.Accounts) == 0 || slices.Contains(c.Accounts, accountID)
}

// LimitedIn reports whether a spend limit covers the quota group.
func (c Caller) LimitedIn(group string) bool {
	_, grouped := c.Limits[group]
	return c.LimitTotal != nil || grouped
}

// ModelInfo is one model the gateway serves.
type ModelInfo struct {
	ID      string
	Name    string
	Efforts []string
	// Slugs are the agy model ids it runs as, one per effort tier.
	Slugs []string
}
