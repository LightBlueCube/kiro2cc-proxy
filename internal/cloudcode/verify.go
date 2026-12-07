package cloudcode

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Google asks an account's owner to verify (phone/SMS or QR check in a
// browser) in two ways on Cloud Code:
//
//  1. A 403 refusal on Cloud Code calls (lbjlaq/Antigravity-Manager#2362):
//     {"error": {"code": 403, "message": "Verify your account to continue.", "status": "PERMISSION_DENIED",
//     "details": [{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "VALIDATION_REQUIRED",
//     "metadata": {"validation_url": "https://accounts.google.com/signin/continue?…", …}}, …]}}
//
//  2. An HTTP 200 /v1internal:loadCodeAssist response with no currentTier and
//     an ineligibleTiers entry carrying reasonCode "VALIDATION_REQUIRED" and
//     validationUrl (followed by 403 SUBSCRIPTION_REQUIRED #3501 on quota and
//     generation calls because loadCodeAssist returned no project).
//
// agy's language server does not surface the validation link over ACP, so the
// proxy reads it from the responses it forwards without altering the body.
const (
	validationRequired   = "VALIDATION_REQUIRED"
	loadCodeAssistSuffix = "/v1internal:loadCodeAssist"
)

// maxErrorBytes bounds the error bodies read; longer ones pass unread.
const maxErrorBytes = 64 << 10

// Verification is Google's request that the account's owner verify the
// account before it serves.
type Verification struct {
	// URL is Google's page for the check, "" when it named none.
	URL string
}

// VerificationFunc learns the account's verification state: non-nil when
// Google asks for one, nil once every call it refused succeeded since.
type VerificationFunc func(*Verification)

// watchVerification tracks, per account, the calls (paths) Google refused
// for a missing verification (both 403 ErrorInfo refusals and HTTP 200
// loadCodeAssist responses with VALIDATION_REQUIRED ineligibleTiers). It
// reports each refusal, and nil once each refused call succeeded.
func (s *Server) watchVerification(account string, resp *http.Response) {
	path := resp.Request.URL.Path
	switch {
	case resp.StatusCode == http.StatusForbidden:
		link, ok := verificationLink(resp)
		if !ok {
			return
		}
		s.recordVerification(account, path, link)
	case resp.StatusCode == http.StatusOK && strings.HasSuffix(path, loadCodeAssistSuffix):
		if link, ok := loadCodeAssistVerificationLink(resp); ok {
			s.recordVerification(account, path, link)
			return
		}
		s.clearPathVerification(account, path)
	case resp.StatusCode/100 == 2:
		s.clearPathVerification(account, path)
	}
}

func (s *Server) recordVerification(account, path, link string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refused[account] == nil {
		s.refused[account] = map[string]string{}
	}
	s.refused[account][path] = link
	s.reportLocked(account, &Verification{URL: link})
}

func (s *Server) clearPathVerification(account, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.refused[account][path]; !ok {
		return
	}
	delete(s.refused[account], path)
	if len(s.refused[account]) == 0 {
		s.reportLocked(account, nil)
	}
}

// ClearVerification forgets the calls refused so far, as after a new
// sign-in or before a recheck: the next refusal reports again.
func (s *Server) ClearVerification(account string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.refused[account]) == 0 {
		return
	}
	delete(s.refused, account)
	s.reportLocked(account, nil)
}

// reportLocked tells the account's watcher; under s.mu, so reports keep
// their order.
func (s *Server) reportLocked(account string, v *Verification) {
	if ap := s.accounts[account]; ap != nil && ap.onVerification != nil {
		ap.onVerification(v)
	}
}

// verificationLink reads a VALIDATION_REQUIRED refusal from resp, leaving
// its body for agy as it was. The link is kept only when it is https.
func verificationLink(resp *http.Response) (string, bool) {
	raw, ok := readErrorBody(resp)
	if !ok {
		return "", false
	}

	var refusal struct {
		Error struct {
			Details []struct {
				Reason   string `json:"reason"`
				Metadata struct {
					ValidationURL string `json:"validation_url"`
				} `json:"metadata"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &refusal) != nil {
		return "", false
	}
	for _, d := range refusal.Error.Details {
		if d.Reason != validationRequired {
			continue
		}
		return validHTTPSURL(d.Metadata.ValidationURL), true
	}
	return "", false
}

// loadCodeAssistVerificationLink reads an HTTP 200 loadCodeAssist response for
// an ineligibleTiers VALIDATION_REQUIRED entry when the account has no active
// tier, leaving resp.Body intact for agy.
func loadCodeAssistVerificationLink(resp *http.Response) (string, bool) {
	raw, ok := readErrorBody(resp)
	if !ok {
		return "", false
	}

	var payload struct {
		CurrentTier     *struct{} `json:"currentTier"`
		PaidTier        *struct{} `json:"paidTier"`
		IneligibleTiers []struct {
			ReasonCode    string `json:"reasonCode"`
			ValidationURL string `json:"validationUrl"`
		} `json:"ineligibleTiers"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return "", false
	}
	if payload.CurrentTier != nil || payload.PaidTier != nil {
		return "", false
	}
	found := false
	for _, tier := range payload.IneligibleTiers {
		if tier.ReasonCode != validationRequired {
			continue
		}
		found = true
		if link := validHTTPSURL(tier.ValidationURL); link != "" {
			return link, true
		}
	}
	return "", found
}

func validHTTPSURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return raw
}

// readErrorBody reads an error response's body, decoded, and puts it back
// for agy as it came. Bodies over maxErrorBytes or in other encodings than
// gzip are not read.
func readErrorBody(resp *http.Response) ([]byte, bool) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes+1))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(raw), resp.Body), resp.Body}
	if err != nil || len(raw) > maxErrorBytes {
		return nil, false
	}

	switch resp.Header.Get("Content-Encoding") {
	case "", "identity":
		return raw, true
	case "gzip":
		unzipped, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, false
		}
		body, err := io.ReadAll(io.LimitReader(unzipped, maxErrorBytes))
		return body, err == nil
	}
	return nil, false
}
