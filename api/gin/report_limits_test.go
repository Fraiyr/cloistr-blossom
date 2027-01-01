package gin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nbd-wtf/go-nostr"
	"github.com/stretchr/testify/require"
)

// sendSigned files a report about the files from addr, signed by a key made
// for this one report, as somebody getting around the limits would.
func (e *preserveEnv) sendSigned(addr, reason string, hashes ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	ev := nostr.Event{Kind: 1984, CreatedAt: nostr.Now(), Content: "see\x00 this"}
	for _, h := range hashes {
		ev.Tags = append(ev.Tags, nostr.Tag{"x", h, reason})
	}
	require.NoError(e.t, ev.Sign(nostr.GeneratePrivateKey()))
	raw, err := json.Marshal(ev)
	require.NoError(e.t, err)
	req := httptest.NewRequest(http.MethodPut, "/report", strings.NewReader(string(raw)))
	req.RemoteAddr = addr
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

// A harmless report must not keep a csam report from the same address out, and
// a moderator can still move the harmless one into that category.
func TestReports_CSAMIsTakenBesideAnotherOpenOne(t *testing.T) {
	e := newPreserveEnv(t)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(e.hash, "other")).Code)
	require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.1:1", "csam", e.hash).Code)
	require.Equal(t, http.StatusConflict, e.sendReport("203.0.113.1:1", reportOf(e.hash, "csam")).Code)
	require.Equal(t, http.StatusConflict, e.sendReport("203.0.113.1:1", reportOf(e.hash, "abuse")).Code)
	_, err := e.db.Exec(`UPDATE reports SET reason = 'csam' WHERE reason = 'other'`)
	require.NoError(t, err)
}

// A new key for every report does not get around the limits.
func TestSignedReports_NewKeysShareTheAddressLimit(t *testing.T) {
	e := newPreserveEnv(t)
	file := func(i int) string { return fmt.Sprintf("%064x", i+1) }
	require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.1:1", "csam", file(0)).Code)
	require.Equal(t, http.StatusConflict, e.sendSigned("203.0.113.1:2", "csam", file(0)).Code, "same file, other key")
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(file(1), "csam")).Code)
	require.Equal(t, http.StatusConflict, e.sendSigned("203.0.113.1:2", "csam", file(1)).Code, "already sent unsigned")
	for i := 2; i < 5; i++ {
		require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.1:1", "csam", file(i)).Code)
	}
	w := e.sendSigned("203.0.113.1:1", "csam", file(5))
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.NotEmpty(t, w.Header().Get("Retry-After"))
	require.Equal(t, http.StatusTooManyRequests, e.sendReport("203.0.113.1:1", reportOf(file(5), "csam")).Code)
	require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.2:1", "csam", file(5)).Code)
}

// Each file in one signed report counts, and the sender is told what was left.
func TestSignedReports_ManyFilesInOne(t *testing.T) {
	e := newPreserveEnv(t)
	var files []string
	for i := 0; i < 8; i++ {
		files = append(files, fmt.Sprintf("%064x", i+1))
	}
	w := e.sendSigned("203.0.113.1:1", "csam", files...)
	require.Equal(t, http.StatusOK, w.Code)
	var got BUD09ReportResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got.ReportIDs, 5)
	require.Contains(t, got.Message, "5 of 8")
	require.NotEmpty(t, w.Header().Get("Retry-After"))
	var n int
	require.NoError(t, e.db.QueryRow(`SELECT count(*) FROM reports`).Scan(&n))
	require.Equal(t, 5, n)
}

func TestSignedReports_WhatIsStoredAndRefused(t *testing.T) {
	e := newPreserveEnv(t)
	require.Equal(t, http.StatusNotFound, e.sendSigned("203.0.113.1:1", "spam", strings.Repeat("ab", 32)).Code, "never had that file")
	require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.1:1", "spam", strings.ToUpper(e.hash)).Code)
	var hash, details, addr, key string
	var unverified bool
	require.NoError(t, e.db.QueryRow(`SELECT blob_hash, details, reporter_addr, reporter_pubkey, unverified FROM reports`).Scan(&hash, &details, &addr, &key, &unverified))
	require.Equal(t, e.hash, hash)
	require.Equal(t, "see this", details)
	require.NotContains(t, addr, "203.0.113")
	require.Len(t, key, 64)
	require.False(t, unverified)

	req := httptest.NewRequest(http.MethodPut, "/report", strings.NewReader(`{"content":"`+strings.Repeat("x", 20<<10)+`"}`))
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "16 KiB")
}

// A full hour of one kind leaves the other open.
func TestSignedAndUnsignedReports_HaveTheirOwnTotals(t *testing.T) {
	for _, unsignedFlood := range []bool{true, false} {
		e := newPreserveEnv(t)
		_, err := e.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200)
			INSERT INTO reports (blob_hash, blob_url, reason, status, created_at, unverified, reporter_addr)
			SELECT 'h' || i, '', 'other', 'pending', CAST(strftime('%s','now') AS INTEGER), $1, 'a' || i FROM n`, unsignedFlood)
		require.NoError(t, err)
		signed, unsigned := http.StatusOK, http.StatusTooManyRequests
		if !unsignedFlood {
			signed, unsigned = http.StatusTooManyRequests, http.StatusCreated
		}
		require.Equal(t, signed, e.sendSigned("203.0.113.1:1", "csam", e.hash).Code)
		require.Equal(t, unsigned, e.sendReport("203.0.113.2:1", reportOf(e.hash, "csam")).Code)
	}
}

// sendReport files an unsigned report from addr, as the plain form does.
func (e *preserveEnv) sendReport(addr string, form url.Values) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/report", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = addr
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

func reportOf(hash, reason string) url.Values {
	return url.Values{"blob_hash": {hash}, "reason": {reason}}
}

func TestUnsignedReports_OneOpenPerFileAndSender(t *testing.T) {
	e := newPreserveEnv(t)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf("https://files.test/"+e.hash+".png", "abuse")).Code, "a link is enough")
	require.Equal(t, http.StatusConflict, e.sendReport("203.0.113.1:2", reportOf(strings.ToUpper(e.hash), "other")).Code)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.2:1", reportOf(e.hash, "abuse")).Code, "somebody else may")
	// One customer's IPv6 addresses are one sender.
	require.Equal(t, http.StatusCreated, e.sendReport("[2001:db8:1:2::1]:1", reportOf(e.hash, "abuse")).Code)
	require.Equal(t, http.StatusConflict, e.sendReport("[2001:db8:1:2:9::7]:1", reportOf(e.hash, "abuse")).Code)
}

func TestUnsignedReports_FivePerSenderAndHour(t *testing.T) {
	e := newPreserveEnv(t)
	file := func(i int) string { return fmt.Sprintf("%064x", i+1) }
	for i := 0; i < 5; i++ {
		require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(file(i), "csam")).Code, "a deleted file can still be reported as csam")
	}
	w := e.sendReport("203.0.113.1:1", reportOf(file(5), "csam"))
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.NotEmpty(t, w.Header().Get("Retry-After"))
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.2:1", reportOf(file(5), "csam")).Code)
	// An hour later the same sender may again.
	_, err := e.db.Exec(`UPDATE reports SET created_at = created_at - 3601`)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(file(6), "csam")).Code)
}

func TestUnsignedReports_LimitForEverybodyTogether(t *testing.T) {
	e := newPreserveEnv(t)
	_, err := e.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200)
		INSERT INTO reports (blob_hash, blob_url, reason, status, created_at, unverified, reporter_addr)
		SELECT 'h' || i, '', 'other', 'pending', CAST(strftime('%s','now') AS INTEGER), TRUE, 'a' || i FROM n`)
	require.NoError(t, err)
	require.Equal(t, http.StatusTooManyRequests, e.sendReport("203.0.113.1:1", reportOf(e.hash, "csam")).Code)
}

func TestUnsignedReports_WhatIsStored(t *testing.T) {
	e := newPreserveEnv(t)
	require.Equal(t, http.StatusNotFound, e.sendReport("203.0.113.1:1", reportOf(strings.Repeat("ab", 32), "copyright")).Code, "never had that file")
	form := reportOf(e.hash, "abuse")
	form.Set("blob_url", "https://evil.example/"+e.hash)
	form.Set("details", "\x00"+strings.Repeat("é", 1500)) // 3000 bytes; the cut falls inside a character
	form.Set("contact", "someone@example.org")
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.9:1", form).Code)
	var details, link, addr, reporter string
	require.NoError(t, e.db.QueryRow(`SELECT details, blob_url, reporter_addr, coalesce(reporter_pubkey, '') FROM reports`).Scan(&details, &link, &addr, &reporter))
	require.True(t, utf8.ValidString(details))
	require.NotContains(t, details, "\x00")
	require.LessOrEqual(t, len(details), 2000)
	require.Contains(t, details, "someone@example.org")
	require.NotContains(t, link, "evil")
	require.NotContains(t, addr, "203.0.113")
	require.Empty(t, reporter)

	form.Set("details", strings.Repeat("x", 20<<10))
	require.Equal(t, http.StatusBadRequest, e.sendReport("203.0.113.10:1", form).Code)
}

// A flood of unsigned reports does not bury a signed one, nor any csam one.
func TestUnsignedReports_AreListedAfterSignedOnes(t *testing.T) {
	e := newPreserveEnv(t)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(e.hash, "abuse")).Code)
	_, err := e.db.Exec(`INSERT INTO reports (blob_hash, blob_url, reason, status, created_at, reporter_pubkey) VALUES ($1, '', 'other', 'pending', 4000000000, 'signed')`, e.hash)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.2:1", reportOf(e.hash, "csam")).Code)
	body := e.call(http.MethodGet, "/admin/api/reports?status=pending", nil).Body.String()
	csam, signed, unsigned := strings.Index(body, `"csam"`), strings.Index(body, `"other"`), strings.Index(body, `"abuse"`)
	require.True(t, csam >= 0 && csam < signed && signed < unsigned, body)
}

// The page's words need the operator's approval: it is off unless switched on.
func TestReportPage_IsOffByDefault(t *testing.T) {
	e := newPreserveEnv(t)
	require.NotEqual(t, http.StatusOK, e.call(http.MethodGet, "/report", nil).Code)
}
