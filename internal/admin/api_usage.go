package admin

import (
	"cmp"
	"net/http"
	"strconv"
	"time"

	"agyrelay/internal/store"
)

const (
	defaultRequestPage = 100
	maxRequestPage     = 500
)

type requestView struct {
	ID int64     `json:"id"`
	At time.Time `json:"at"`
	// Key is the key's name.
	Key     string `json:"key"`
	KeyHash string `json:"key_hash"`
	// Account is the account's name; AccountID is its immutable UUID.
	Account   string `json:"account"`
	AccountID string `json:"account_id"`
	Model     string `json:"model"`
	Slug      string `json:"slug"`
	// Effort is the tier sent to agy, "" for a model without tiers.
	Effort string `json:"effort"`
	API    string `json:"api"`
	Stream bool   `json:"stream"`
	Anchor string `json:"anchor"`
	Mode   string `json:"mode"`
	// ReplayReason is set for mode "replay".
	ReplayReason string   `json:"replay_reason"`
	Status       string   `json:"status"`
	Error        string   `json:"error"`
	Finish       string   `json:"finish"`
	DurationMS   int64    `json:"duration_ms"`
	TTFTMS       *int64   `json:"ttft_ms"`
	Input        int64    `json:"input"`
	Cached       int64    `json:"cached"`
	Output       int64    `json:"output"`
	Reasoning    int64    `json:"reasoning"`
	CostUSD      *float64 `json:"cost_usd"`
	QuotaGroup   string   `json:"quota_group"`
	QuotaUsed    *float64 `json:"quota_used"`
	// QuotaSkip is why quota_used stays null for good; "" while pending.
	QuotaSkip string `json:"quota_skip"`
	// Session is the ACP session that served the request.
	Session string `json:"session"`
	// Upstream counts the captured upstream calls still kept; admin
	// routes only.
	Upstream int `json:"upstream"`
	// Serial holds the 0-token serial tool-call continuations of this
	// request in chronological order, omitted when none ran.
	Serial []requestView `json:"serial,omitempty"`
}

// queryFilter reads key (a key hash), model, account, and since/until
// (Unix ms). On /user/api/ routes, the key filter is pinned to the
// authenticated key.
func queryFilter(r *http.Request) (store.RequestFilter, bool) {
	q := r.URL.Query()
	f := store.RequestFilter{KeyHash: q.Get("key"), Model: q.Get("model"), Account: q.Get("account")}
	if k, ok := currentUserKey(r); ok {
		f.KeyHash = k.Hash
	}
	for name, dst := range map[string]*time.Time{"since": &f.Since, "until": &f.Until} {
		raw := q.Get(name)
		if raw == "" {
			continue
		}
		ms, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return f, false
		}
		*dst = time.UnixMilli(ms)
	}
	return f, true
}

func (h *Handler) listRequests(w http.ResponseWriter, r *http.Request) {
	f, ok := queryFilter(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "since and until are Unix milliseconds")
		return
	}
	q := r.URL.Query()
	before, limit := int64(0), defaultRequestPage
	if raw := q.Get("before"); raw != "" {
		var err error
		if before, err = strconv.ParseInt(raw, 10, 64); err != nil {
			writeError(w, http.StatusBadRequest, "before must be a request id")
			return
		}
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxRequestPage {
			writeError(w, http.StatusBadRequest, "limit must be between 1 and 500")
			return
		}
		limit = n
	}
	rows, err := h.store.Requests(r.Context(), f, before, limit)
	if err != nil {
		h.internalError(w, "list requests", err)
		return
	}
	_, forKey := currentUserKey(r)
	out := make([]requestView, len(rows))
	for i, row := range rows {
		out[i] = toRequestView(row, forKey)
	}
	writeJSON(w, http.StatusOK, out)
}

func toRequestView(row store.Request, forKey bool) requestView {
	v := requestView{
		ID: row.ID, At: row.At, Key: row.KeyName, KeyHash: row.KeyHash, Account: cmp.Or(row.AccountName, row.Account), AccountID: row.Account, Model: row.Model, Slug: row.Slug, Effort: row.Effort, API: row.API,
		Stream: row.Stream, Anchor: row.Anchor, Mode: row.Mode, ReplayReason: row.ReplayReason, Status: row.Status, Error: row.Error, Finish: row.Finish,
		DurationMS: row.Duration.Milliseconds(), Input: row.Input, Cached: row.Cached, Output: row.Output,
		Reasoning: row.Reasoning, CostUSD: row.CostUSD, QuotaGroup: row.QuotaGroup, QuotaUsed: row.QuotaUsed, QuotaSkip: string(row.QuotaSkip), Session: row.Session,
	}
	if row.TTFT != nil {
		ms := row.TTFT.Milliseconds()
		v.TTFTMS = &ms
	}
	if !forKey {
		v.Upstream = row.Upstream
	}
	if len(row.Serial) > 0 {
		v.Serial = make([]requestView, len(row.Serial))
		for i, sub := range row.Serial {
			v.Serial[i] = toRequestView(sub, forKey)
		}
	}
	return v
}

// summarize serves totals grouped by ?by=key|model|account|day|day_key|hour|hour_key;
// days and hours use the browser's zone, ?tz = minutes east of UTC.
func (h *Handler) summarize(w http.ResponseWriter, r *http.Request) {
	f, ok := queryFilter(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "since and until are Unix milliseconds")
		return
	}
	q := r.URL.Query()
	tz := 0
	if raw := q.Get("tz"); raw != "" {
		var err error
		if tz, err = strconv.Atoi(raw); err != nil || tz < -14*60 || tz > 14*60 {
			writeError(w, http.StatusBadRequest, "tz is minutes east of UTC")
			return
		}
	}
	by := store.SummaryBy(q.Get("by"))
	switch by {
	case store.ByKey, store.ByModel, store.ByAccount, store.ByDay, store.ByDayKey, store.ByHour, store.ByHourKey:
	default:
		writeError(w, http.StatusBadRequest, "by must be key, model, account, day, day_key, hour, or hour_key")
		return
	}
	sums, err := h.store.Summarize(r.Context(), f, by, time.Duration(tz)*time.Minute)
	if err != nil {
		h.internalError(w, "summarize requests", err)
		return
	}
	if sums == nil {
		sums = []store.Summary{}
	}
	writeJSON(w, http.StatusOK, sums)
}

// quota serves the weekly-quota use of matching requests by key, account,
// and quota group.
func (h *Handler) quota(w http.ResponseWriter, r *http.Request) {
	f, ok := queryFilter(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "since and until are Unix milliseconds")
		return
	}
	report, err := h.control.Quota(r.Context(), f)
	if err != nil {
		h.internalError(w, "quota use", err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// filterValues lists the keys, models, and accounts seen since ?since.
func (h *Handler) filterValues(w http.ResponseWriter, r *http.Request) {
	f, ok := queryFilter(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "since is Unix milliseconds")
		return
	}
	keys := []store.RequestKey{}
	if _, isUser := currentUserKey(r); !isUser {
		var err error
		keys, err = h.store.RequestKeys(r.Context(), f.Since)
		if err != nil {
			h.internalError(w, "list filter values", err)
			return
		}
		if keys == nil {
			keys = []store.RequestKey{}
		}
	}
	out := map[string]any{"key": keys}
	distinctFilter := store.RequestFilter{KeyHash: f.KeyHash, Since: f.Since}
	models, err := h.store.Distinct(r.Context(), store.ByModel, distinctFilter)
	if err != nil {
		h.internalError(w, "list filter values", err)
		return
	}
	if models == nil {
		models = []string{}
	}
	out["model"] = models
	accounts, err := h.store.RequestAccounts(r.Context(), distinctFilter)
	if err != nil {
		h.internalError(w, "list filter values", err)
		return
	}
	if accounts == nil {
		accounts = []store.RequestAccount{}
	}
	out["account"] = accounts
	earliest, err := h.store.EarliestRequest(r.Context(), store.RequestFilter{KeyHash: f.KeyHash})
	if err != nil {
		h.internalError(w, "list filter values", err)
		return
	}
	var earliestMS int64
	if !earliest.IsZero() {
		earliestMS = earliest.UnixMilli()
	}
	out["earliest_at"] = earliestMS
	writeJSON(w, http.StatusOK, out)
}
