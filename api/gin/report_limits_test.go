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
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
)

// sendSigned files a report about the files from addr, signed by a key made
// for this one report, as somebody getting around the limits would.
func (e *preserveEnv) sendSigned(addr, reason string, hashes ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	ev := nostr.Event{Kind: 1984, CreatedAt: nostr.Now(), Content: "see\x00 this"}
	for _, h := range hashes {
		ev.Tags = append(ev.Tags, nostr.Tag{"x", h, reason})
	}
	return e.sendEvent(addr, ev)
}

func (e *preserveEnv) sendEvent(addr string, ev nostr.Event) *httptest.ResponseRecorder {
	e.t.Helper()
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
	files := e.someFiles(6)
	file := func(i int) string { return files[i] }
	require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.1:1", "abuse", file(0)).Code)
	require.Equal(t, http.StatusConflict, e.sendSigned("203.0.113.1:2", "abuse", file(0)).Code, "same file, other key")
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(file(1), "abuse")).Code)
	require.Equal(t, http.StatusConflict, e.sendSigned("203.0.113.1:2", "abuse", file(1)).Code, "already sent unsigned")
	for i := 2; i < 5; i++ {
		require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.1:1", "abuse", file(i)).Code)
	}
	w := e.sendSigned("203.0.113.1:1", "abuse", file(5))
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.NotEmpty(t, w.Header().Get("Retry-After"))
	require.Equal(t, http.StatusTooManyRequests, e.sendReport("203.0.113.1:1", reportOf(file(5), "abuse")).Code)
	require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.2:1", "abuse", file(5)).Code)
}

// Each file in one signed report counts, and the sender is told what was left.
func TestSignedReports_ManyFilesInOne(t *testing.T) {
	e := newPreserveEnv(t)
	w := e.sendSigned("203.0.113.1:1", "abuse", e.someFiles(8)...)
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

// In one report of both kinds, the full limit of one leaves the other open.
func TestSignedReports_MixedKindsInOne(t *testing.T) {
	e := newPreserveEnv(t)
	files := e.someFiles(8)
	ev := nostr.Event{Kind: 1984, CreatedAt: nostr.Now()}
	for _, f := range files[:7] {
		ev.Tags = append(ev.Tags, nostr.Tag{"x", f, "abuse"})
	}
	ev.Tags = append(ev.Tags, nostr.Tag{"x", files[7], "csam"})
	require.Equal(t, http.StatusOK, e.sendEvent("203.0.113.1:1", ev).Code)
	var csam, other int
	require.NoError(t, e.db.QueryRow(`SELECT count(*) FILTER (WHERE reason = 'csam'), count(*) FILTER (WHERE reason <> 'csam') FROM reports`).Scan(&csam, &other))
	require.Equal(t, 1, csam, "named last, after the other kind was full")
	require.Equal(t, 5, other)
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

// someFiles are n files this server has removed, which can still be reported.
func (e *preserveEnv) someFiles(n int) []string {
	e.t.Helper()
	files := make([]string, n)
	for i := range files {
		files[i] = fmt.Sprintf("%064x", i+1)
		_, err := e.db.Exec(`INSERT INTO removed_blobs (hash, reason, removed_by, report_id, created_at) VALUES ($1, 'test', '', 0, 1)`, files[i])
		require.NoError(e.t, err)
	}
	return files
}

// flood files 200 reports of one kind from 200 addresses.
func (e *preserveEnv) flood(reason string, unverified bool) {
	e.t.Helper()
	_, err := e.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200)
		INSERT INTO reports (blob_hash, blob_url, reason, status, created_at, unverified, reporter_addr)
		SELECT 'h' || i, '', $1, 'pending', CAST(strftime('%s','now') AS INTEGER), $2, 'a' || i FROM n`, reason, unverified)
	require.NoError(e.t, err)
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
	files := e.someFiles(7)
	for _, f := range files[:5] {
		require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(f, "abuse")).Code)
	}
	w := e.sendReport("203.0.113.1:1", reportOf(files[5], "abuse"))
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.NotEmpty(t, w.Header().Get("Retry-After"))
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.2:1", reportOf(files[5], "abuse")).Code)
	// An hour later the same sender may again.
	_, err := e.db.Exec(`UPDATE reports SET created_at = created_at - 3601`)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(files[6], "abuse")).Code)
}

// csam reports have 30 an hour per address, which the other kinds neither use
// up nor get any of.
func TestReports_CSAMHasItsOwnAllowancePerAddress(t *testing.T) {
	e := newPreserveEnv(t)
	files := e.someFiles(6)
	for _, f := range files[:5] {
		require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(f, "abuse")).Code)
	}
	require.Equal(t, http.StatusTooManyRequests, e.sendReport("203.0.113.1:1", reportOf(files[5], "abuse")).Code)
	unknown := func(i int) string { return fmt.Sprintf("%064x", 1000+i) } // a deleted file can still be reported as csam
	for i := 0; i < 30; i++ {
		if i%2 == 0 {
			require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(unknown(i), "csam")).Code, i)
		} else {
			require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.1:1", "csam", unknown(i)).Code, i)
		}
	}
	require.Equal(t, http.StatusTooManyRequests, e.sendReport("203.0.113.1:1", reportOf(unknown(30), "csam")).Code)
	require.Equal(t, http.StatusTooManyRequests, e.sendSigned("203.0.113.1:1", "csam", unknown(30)).Code)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.2:1", reportOf(unknown(30), "csam")).Code)

	// The other way round: csam reports leave room for the others.
	_, err := e.db.Exec(`DELETE FROM reports WHERE reason <> 'csam'`)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(files[0], "abuse")).Code)
}

// Made-up hashes do not use up the room for reports about files that are here,
// neither the totals nor one address's share (found by cloistr-audit).
func TestReports_MadeUpFilesDoNotShutOutRealOnes(t *testing.T) {
	for _, signed := range []bool{false, true} {
		e := newPreserveEnv(t)
		send := func(addr, hash string) int {
			if signed {
				return e.sendSigned(addr, "csam", hash).Code / 100
			}
			return e.sendReport(addr, reportOf(hash, "csam")).Code / 100
		}
		taken := 0
		for a := 1; a <= 7; a++ {
			for i := 0; i < 30; i++ {
				if send(fmt.Sprintf("203.0.113.%d:1", a), fmt.Sprintf("%064x", a*1000+i)) == 2 {
					taken++
				}
			}
		}
		require.Equal(t, 200, taken, "made-up ones have a limit")
		require.Equal(t, 1.0, testutil.ToFloat64(metrics.CSAMReportsFull))
		require.Equal(t, 2, send("203.0.113.1:1", e.hash), "the first about a file that is here, from an address that is full")
		require.Equal(t, 2, send("203.0.113.2:1", e.hash), "the second, from another full address")
		require.Equal(t, 2, send("198.51.100.9:1", e.hash))
	}
}

// Even with every total for files that are here reached, the first open report
// about one more is taken; the second about it is not.
func TestReports_FirstCSAMReportAboutAFileHereIsNeverRefused(t *testing.T) {
	e := newPreserveEnv(t)
	for _, unverified := range []bool{true, false} {
		e.flood("csam", unverified)
	}
	_, err := e.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 200)
		INSERT INTO blobs (pubkey, hash, type, size, blob, created) SELECT '', 'h' || i, '', 0, x'', 1 FROM n`)
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(e.hash, "csam")).Code)
	require.Equal(t, http.StatusTooManyRequests, e.sendReport("203.0.113.2:1", reportOf(e.hash, "csam")).Code)
	require.Equal(t, http.StatusTooManyRequests, e.sendSigned("203.0.113.2:1", "csam", e.hash).Code)
	// Decided: the next one is the first open one again.
	_, err = e.db.Exec(`UPDATE reports SET status = 'dismissed' WHERE blob_hash = $1`, e.hash)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, e.sendSigned("203.0.113.2:1", "csam", e.hash).Code)
}

// The link a moderator gets is ours, whatever Host the sender claims.
func TestReports_LinkIsNotFromTheSender(t *testing.T) {
	e := newPreserveEnv(t)
	req := httptest.NewRequest(http.MethodPost, "/report", strings.NewReader(reportOf(e.hash, "abuse").Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Host = "evil.example"
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	require.Equal(t, http.StatusCreated, w.Code)
	var link string
	require.NoError(t, e.db.QueryRow(`SELECT blob_url FROM reports`).Scan(&link))
	require.Equal(t, "https://"+adminTestServer+"/"+e.hash, link)
}

// The totals: signed and unsigned, csam and the rest, each have their own, and
// a full csam total raises the figure the alert reads.
func TestReports_TotalsAreCountedApart(t *testing.T) {
	for _, full := range []struct {
		reason     string
		unverified bool
	}{{"other", true}, {"other", false}, {"csam", true}, {"csam", false}} {
		t.Run(fmt.Sprint(full), func(t *testing.T) {
			e := newPreserveEnv(t)
			e.flood(full.reason, full.unverified)
			for _, reason := range []string{"other", "csam"} {
				unsigned, signed := http.StatusCreated, http.StatusOK
				if reason == full.reason && full.unverified {
					unsigned = http.StatusTooManyRequests
				}
				if reason == full.reason && !full.unverified {
					signed = http.StatusTooManyRequests
				}
				file := e.hash
				if reason == "csam" {
					file = strings.Repeat("cd", 32) // not here, as those of the flood
				}
				require.Equal(t, unsigned, e.sendReport("203.0.113.1:1", reportOf(file, reason)).Code, reason)
				require.Equal(t, signed, e.sendSigned("203.0.113.2:1", reason, file).Code, reason)
			}
			want := 0.0
			if full.reason == "csam" {
				want = 1
			}
			require.Equal(t, want, testutil.ToFloat64(metrics.CSAMReportsFull))
		})
	}
}

// The last report that still fits raises the figure at once, not at the next
// minute's refresh.
func TestReports_TheFigureRisesWithTheLastOne(t *testing.T) {
	e := newPreserveEnv(t)
	e.flood("csam", true)
	_, err := e.db.Exec(`DELETE FROM reports WHERE blob_hash = 'h1'`)
	require.NoError(t, err)
	metrics.CSAMReportsFull.Set(0)
	require.Equal(t, http.StatusCreated, e.sendReport("203.0.113.1:1", reportOf(strings.Repeat("cd", 32), "csam")).Code)
	require.Equal(t, 1.0, testutil.ToFloat64(metrics.CSAMReportsFull))
}

func TestTooManyReports_SaysHowElseToReport(t *testing.T) {
	require.Equal(t, "Too many reports were sent in the last hour. Please try again later.", tooManyReports(""))
	require.Contains(t, tooManyReports("Write to somebody@example.org."), "later. Write to somebody@example.org.")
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
