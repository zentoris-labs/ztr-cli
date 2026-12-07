package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// shortSchemaWait shrinks the poll seams for one test.
func shortSchemaWait(t *testing.T, interval, max time.Duration) {
	t.Helper()
	oldInterval, oldMax := schemaPollInterval, schemaWaitMax
	schemaPollInterval, schemaWaitMax = interval, max
	t.Cleanup(func() { schemaPollInterval, schemaWaitMax = oldInterval, oldMax })
}

const schemaDefinitionFixture = `{"name":"store","definition":{"components":[
	{"id":"db","variants":[{"type":"container","image":"repo@sha256:bb"}],
	 "schema":{"type":"versioned","files":{"0001_init.sql":"CREATE TABLE t (id int);"}}}
]}}`

// schemaServer answers the version POST with schemaStatus and then each schema GET with the
// next body of reads (the last one repeating). It counts the GETs.
func schemaServer(t *testing.T, postStatus string, reads ...func(w http.ResponseWriter)) (*deps, *atomic.Int32) {
	t.Helper()
	var gets atomic.Int32
	d, _ := apiDeps(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/services/svc_1/versions":
			io.WriteString(w, `{"id":"ver-1","track":"v1","versionNumber":3,"schemaStatus":"`+postStatus+`"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/services/svc_1/versions/ver-1/schema":
			if got := r.Header.Get("Authorization"); got != "Bearer fake-token" {
				t.Errorf("schema read with %q, want the identity that published", got)
			}
			n := int(gets.Add(1)) - 1
			if n >= len(reads) {
				n = len(reads) - 1
			}
			reads[n](w)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return d, &gets
}

func body(s string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) { io.WriteString(w, s) }
}

const compilingBody = `{"status":"compiling","type":"versioned"}`

const readyBody = `{"status":"ready","type":"versioned","hash":"sha256:aa","compiledAt":"2026-12-01T00:00:00Z",
 "steps":[{"name":"0001_init.sql","digest":"sha256:bb","sql":"CREATE TABLE t (id int);","transactional":true,
  "destructive":false,"hazards":[],"lint":[]}],
 "report":{"accepted":true,"refusals":[],"lint":[],"omittedFindings":0,"files":[
  {"name":"0001_init.sql","checksum":"sha256:bb","new":true,"transactional":true,"statements":1,"refused":false,
   "destructive":true,"refusals":[],
   "destructiveChanges":[{"rule":"drop-column","message":"drops column t.legacy","line":4,"statement":2}],
   "hazards":[{"rule":"lock-hazard","message":"CREATE INDEX blocks writes; use CONCURRENTLY","line":7,"statement":3}],
   "lint":[]}]}}`

const rejectedBody = `{"status":"rejected","type":"versioned",
 "report":{"accepted":false,"lint":[],"omittedFindings":2,
  "refusals":[{"rule":"changed-published-file","file":"0001_init.sql","message":"0001_init.sql changed since it was published; restore it and add a new file"}],
  "files":[{"name":"0002_idx.sql","checksum":"sha256:cc","new":true,"transactional":true,"statements":1,"refused":true,
   "destructive":false,"destructiveChanges":[],"hazards":[],"lint":[],
   "refusals":[{"rule":"non-transactional-statement","message":"CREATE INDEX CONCURRENTLY cannot run in a transaction; add the line -- zentoris:txmode none","line":1,"statement":1}]}]}}`

func TestServicePublishWaitsForSchemaReady(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, gets := schemaServer(t, "compiling", body(compilingBody), body(compilingBody), body(readyBody))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err != nil {
		t.Fatalf("err = %v, progress:\n%s", err, progress)
	}
	if gets.Load() != 3 {
		t.Errorf("schema read %d times, want 3 (until it left compiling)", gets.Load())
	}
	for _, want := range []string{
		"waiting for the schema compile",
		"schema ready (versioned)",
		"0001_init.sql: destructive",
		"destructive line 4 statement 2 [drop-column]: drops column t.legacy",
		"lock hazard line 7 statement 3 [lock-hazard]: CREATE INDEX blocks writes; use CONCURRENTLY",
	} {
		if !strings.Contains(progress, want) {
			t.Errorf("progress missing %q:\n%s", want, progress)
		}
	}

	var result struct {
		VersionID string `json:"versionId"`
		Schema    struct {
			Status string `json:"status"`
			Hash   string `json:"hash"`
			Report struct {
				Accepted bool `json:"accepted"`
			} `json:"report"`
			Steps any `json:"steps"`
		} `json:"schema"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("stdout %q is not one JSON document: %v", out, err)
	}
	if result.VersionID != "ver-1" || result.Schema.Status != "ready" || result.Schema.Hash != "sha256:aa" ||
		!result.Schema.Report.Accepted {
		t.Errorf("result = %+v", result)
	}
	if result.Schema.Steps != nil || strings.Contains(out, "CREATE TABLE") {
		t.Errorf("stdout carries the steps' SQL, want the outcome and report only:\n%s", out)
	}
}

func TestServicePublishFailsOnRejectedSchema(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, _ := schemaServer(t, "compiling", body(compilingBody), body(rejectedBody))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if !errors.Is(err, errSchemaRejected) {
		t.Fatalf("err = %v, want the rejection (a non-zero exit)", err)
	}
	for _, want := range []string{
		"schema rejected (versioned)",
		"refused 0001_init.sql [changed-published-file]: 0001_init.sql changed since it was published",
		"0002_idx.sql: refused",
		"refused line 1 statement 1 [non-transactional-statement]: CREATE INDEX CONCURRENTLY cannot run in a transaction; add the line -- zentoris:txmode none",
		"2 more findings left out of the report",
	} {
		if !strings.Contains(progress, want) {
			t.Errorf("progress missing %q:\n%s", want, progress)
		}
	}
	// The version exists even though its schema was rejected: the pipeline still gets its id.
	if !strings.Contains(out, `"versionId": "ver-1"`) || !strings.Contains(out, `"status": "rejected"`) {
		t.Errorf("stdout = %s, want the version and its rejected status", out)
	}
}

// A schema the platform compiled within the publish request is read once, for its report.
func TestServicePublishReadsReportOfSchemaCompiledInRequest(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, gets := schemaServer(t, "ready", body(readyBody))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	_, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err != nil {
		t.Fatal(err)
	}
	if gets.Load() != 1 {
		t.Errorf("schema read %d times, want 1", gets.Load())
	}
	if strings.Contains(progress, "waiting") || !strings.Contains(progress, "schema ready") {
		t.Errorf("progress = %s", progress)
	}
}

func TestServicePublishSchemaWaitTimesOut(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 300*time.Millisecond)
	d, gets := schemaServer(t, "compiling", body(compilingBody))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, _, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err == nil {
		t.Fatal("want a timeout error")
	}
	for _, want := range []string{"the version is published: ver-1", "still compiling after 300ms", "do not publish again"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
	if gets.Load() < 2 {
		t.Errorf("schema read %d times, want it polled", gets.Load())
	}
	if !strings.Contains(out, `"versionId": "ver-1"`) {
		t.Errorf("stdout = %s, want the published version's id", out)
	}
}

// The publish needs no read scope, the compile poll does: a 403 there names the scope.
func TestServicePublishSchemaReadForbiddenNamesScope(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, _ := schemaServer(t, "compiling", func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"type":"/errors/forbidden","title":"Forbidden","status":403}`)
	})
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, _, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"the version is published: ver-1", "usually means the token lacks the main:services:read scope",
		"api 403", "do not publish again", "GET /api/services/svc_1/versions/ver-1/schema"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
	if !strings.Contains(out, `"versionId": "ver-1"`) {
		t.Errorf("stdout = %s, want the published version's id", out)
	}
}

func TestServicePublishUnknownSchemaStatusFails(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, _ := schemaServer(t, "compiling", body(`{"status":"queued"}`))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, _, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err == nil || !strings.Contains(err.Error(), `unknown compile status "queued"`) ||
		!strings.Contains(err.Error(), "do not publish again") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out, `"versionId": "ver-1"`) {
		t.Errorf("stdout = %s, want the published version's id", out)
	}
}

func TestServicePublishRejectedWithoutReport(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, _ := schemaServer(t, "rejected", body(`{"status":"rejected","type":"versioned","report":null}`))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if !errors.Is(err, errSchemaRejected) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(progress, "the platform gave no compile report") {
		t.Errorf("progress = %s", progress)
	}
	if strings.Contains(out, `"report"`) {
		t.Errorf("stdout = %s, want no report key for a null report", out)
	}
}

func status(code int) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(code)
		io.WriteString(w, `{"title":"Failed","status":`+strconv.Itoa(code)+`}`)
	}
}

// A read that fails for a passing reason - a 5xx, a 429, the network - is tried again.
func TestServicePublishSchemaReadRetriesTransientFailures(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, gets := schemaServer(t, "compiling", body(compilingBody), status(http.StatusBadGateway),
		status(http.StatusTooManyRequests), body(readyBody))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err != nil {
		t.Fatalf("err = %v, progress:\n%s", err, progress)
	}
	if gets.Load() != 4 || !strings.Contains(out, `"status": "ready"`) {
		t.Errorf("gets = %d, stdout = %s", gets.Load(), out)
	}
	if !strings.Contains(progress, "api 502") {
		t.Errorf("progress = %s, want the failed read named", progress)
	}
}

func TestServicePublishSchemaReadRetriesNetworkErrors(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, gets := schemaServer(t, "compiling", func(w http.ResponseWriter) {
		// Drop the connection without an answer.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		conn.Close()
	}, body(readyBody))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	if _, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1"); err != nil {
		t.Fatalf("err = %v, progress:\n%s", err, progress)
	}
	if gets.Load() != 2 {
		t.Errorf("gets = %d, want the dropped read tried again", gets.Load())
	}
}

// A 4xx other than 429 is not retried.
func TestServicePublishSchemaReadFailsFastOnClientError(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, gets := schemaServer(t, "compiling", status(http.StatusNotFound), body(readyBody))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	_, _, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err == nil || !strings.Contains(err.Error(), "api 404") || gets.Load() != 1 {
		t.Fatalf("err = %v, gets = %d", err, gets.Load())
	}
}

// When the publish already said ready, a report that cannot be read is a warning, not a failure.
func TestServicePublishReadyReportUnreadableWarns(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, _ := schemaServer(t, "ready", status(http.StatusForbidden))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err != nil {
		t.Fatalf("err = %v, want exit 0: the publish already said ready", err)
	}
	if !strings.Contains(progress, "warning: the schema is ready") || !strings.Contains(progress, "main:services:read") {
		t.Errorf("progress = %s", progress)
	}
	if !strings.Contains(out, `"versionId": "ver-1"`) || !strings.Contains(out, `"status": "ready"`) {
		t.Errorf("stdout = %s", out)
	}
}

func TestServicePublishRejectedReportUnreadableFails(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 5*time.Second)
	d, _ := schemaServer(t, "rejected", status(http.StatusForbidden))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, _, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if !errors.Is(err, errSchemaRejected) || !strings.Contains(err.Error(), "report could not be read") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out, `"versionId": "ver-1"`) || !strings.Contains(out, `"status": "rejected"`) {
		t.Errorf("stdout = %s", out)
	}
}

// The publish said the version has a schema, so a read without a compile status ({} or an empty
// body) is an inconsistency, never "no schema": the wait falls back on the publish's status.
func TestServicePublishSchemaAnswerWithoutStatus(t *testing.T) {
	for _, tc := range []struct {
		name, post string
		read       func(w http.ResponseWriter)
		wantErr    []string // empty: exit 0
		wantStatus string
	}{
		{"ready, {}", "ready", body(`{}`), nil, "ready"},
		{"ready, empty body", "ready", body(``), nil, "ready"},
		{"rejected, {}", "rejected", body(`{}`), []string{"was rejected", "gave no compile report"}, "rejected"},
		{"compiling, {} until the deadline", "compiling", body(`{}`),
			[]string{"could not be read within", "without a compile status", "do not publish again"}, "compiling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortSchemaWait(t, time.Millisecond, 100*time.Millisecond)
			d, _ := schemaServer(t, tc.post, tc.read)
			file := writeFixture(t, "store.json", schemaDefinitionFixture)

			out, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
			if len(tc.wantErr) == 0 && err != nil {
				t.Fatalf("err = %v, want exit 0", err)
			}
			for _, want := range tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to contain %q", err, want)
				}
			}
			if tc.post == "rejected" && !errors.Is(err, errSchemaRejected) {
				t.Errorf("err = %v, want the rejection", err)
			}
			if err != nil && strings.Contains(err.Error(), "see the report above") {
				t.Errorf("err = %v points at a report that was not printed", err)
			}
			if strings.Contains(progress, "declares no schema") {
				t.Errorf("progress = %s, want no \"no schema\" reading", progress)
			}
			if !strings.Contains(out, `"status": "`+tc.wantStatus+`"`) || !strings.Contains(out, `"versionId": "ver-1"`) {
				t.Errorf("stdout = %s, want schema.status %s", out, tc.wantStatus)
			}
		})
	}
}

// A wait whose reads all failed reports the last failure, not "still compiling", and it names
// a failure once rather than on every retry.
func TestServicePublishSchemaWaitTimesOutOnFailedReads(t *testing.T) {
	shortSchemaWait(t, time.Millisecond, 200*time.Millisecond)
	d, gets := schemaServer(t, "compiling", status(http.StatusServiceUnavailable))
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	_, progress, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err == nil || !strings.Contains(err.Error(), "could not be read within 200ms") ||
		!strings.Contains(err.Error(), "api 503") || strings.Contains(err.Error(), "still compiling") {
		t.Fatalf("err = %v", err)
	}
	if gets.Load() < 5 {
		t.Fatalf("gets = %d, want many retries for this test to mean anything", gets.Load())
	}
	if n := strings.Count(progress, "trying again"); n != 1 {
		t.Errorf("%d \"trying again\" lines for %d reads, want 1:\n%s", n, gets.Load(), progress)
	}
}

// An interrupt, mid-read or mid-sleep, still prints the published version and says so.
func TestServicePublishInterruptedWhileWaiting(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		hang     bool
	}{
		{"mid-sleep", time.Hour, false},
		{"mid-read", time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shortSchemaWait(t, tc.interval, time.Hour)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			d, _ := schemaServer(t, "compiling", func(w http.ResponseWriter) {
				if tc.hang {
					cancel()
					<-release
					return
				}
				io.WriteString(w, compilingBody)
				go func() { time.Sleep(20 * time.Millisecond); cancel() }()
			})
			file := writeFixture(t, "store.json", schemaDefinitionFixture)

			cmd := newServicePublishCmd(d)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			var out, errBuf bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errBuf)
			cmd.SetArgs([]string{"-f", file, "--service-id", "svc_1"})
			err := cmd.ExecuteContext(ctx)
			if err == nil || !strings.HasPrefix(err.Error(),
				"interrupted while waiting for the schema compile; the version is published: ver-1; do not publish again") {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(out.String(), `"versionId": "ver-1"`) {
				t.Errorf("stdout = %s, want the published version's id", out.String())
			}
		})
	}
}

// Only the wait's own deadline is a timeout: a 403 answered as the deadline passes is the 403,
// and the HTTP client's own timeout (DeadlineExceeded too) is a network error to retry.
func TestSchemaReadOutcomeAtTheDeadline(t *testing.T) {
	d, _ := apiDeps(t, func(w http.ResponseWriter, _ *http.Request) { status(http.StatusForbidden)(w) })
	forbidden := d.api.Do(context.Background(), http.MethodGet, "/x", nil, "", nil)
	w := schemaWait{d: d, progress: io.Discard, serviceID: "svc_1", versionID: "ver-1"}

	expired, cancel := context.WithTimeout(context.Background(), -time.Second)
	defer cancel()
	if _, err := w.readOutcome(context.Background(), expired, forbidden, nil); err == nil ||
		!strings.Contains(err.Error(), "api 403") || strings.Contains(err.Error(), "still compiling") {
		t.Errorf("403 at the deadline -> %v, want the 403", err)
	}
	if _, err := w.readOutcome(context.Background(), expired, context.DeadlineExceeded, nil); err == nil ||
		!strings.Contains(err.Error(), "still compiling") {
		t.Errorf("deadline -> %v, want the timeout", err)
	}
	clientTimeout := &url.Error{Op: "Get", URL: "x", Err: context.DeadlineExceeded}
	if pause, err := w.readOutcome(context.Background(), context.Background(), clientTimeout, nil); err != nil || pause == 0 {
		t.Errorf("client timeout -> %v, %v, want a retry", pause, err)
	}
}

func TestPrintCompileReportBlanksControlCharacters(t *testing.T) {
	var buf bytes.Buffer
	printCompileReport(&buf, &versionSchema{Status: "rejected", Report: json.RawMessage(
		`{"accepted":false,"files":[],"lint":[],"omittedFindings":0,
		  "refusals":[{"rule":"r","message":"bad\u001b[2Jthing\nnext"}]}`)})
	if strings.ContainsAny(buf.String(), "\x1b") || !strings.Contains(buf.String(), "bad [2Jthing next") {
		t.Errorf("report = %q", buf.String())
	}
}

func TestHumanDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{10 * time.Minute: "10 minutes", time.Minute: "1 minute",
		300 * time.Millisecond: "300ms"} {
		if got := humanDuration(d); got != want {
			t.Errorf("humanDuration(%s) = %q, want %q", d, got, want)
		}
	}
}

// A declarative refusal that tells its author to add "the line below" carries that line in its
// lines; the readable report prints each one under the finding, verbatim and on a line of its own,
// so it can be copied as is.
func TestPrintCompileReportPrintsAFindingsLines(t *testing.T) {
	var buf bytes.Buffer
	printCompileReport(&buf, &versionSchema{Status: "rejected", Type: "declarative", Report: json.RawMessage(
		`{"accepted":false,"files":[],"lint":[],"omittedFindings":0,"refusals":[
		  {"rule":"possible-rename","file":"schema.sql","line":3,
		   "message":"the table public.new is added and public.old is dropped. If public.new is public.old renamed, keep its data: add the line below directly before public.new's CREATE TABLE",
		   "lines":["-- zentoris:renamed from=public.old"]},
		  {"rule":"unacknowledged-drop",
		   "message":"the step drops table public.old; acknowledge that by replacing the schema's allowDrops with the line below (it counts only for this parent version)",
		   "lines":["\"allowDrops\": {\"from\": \"sha256:ab\", \"objects\": [\"table public.old\"]}"]},
		  {"rule":"not-expressible","message":"the compiled schema differs from the declared one: the diff engine cannot express the lines below; remove them",
		   "lines":["- COMMENT ON TABLE public.t IS 'x';","+ COMMENT ON TABLE public.t IS 'y';"],"omittedLines":3},
		  {"rule":"no-lines","message":"a finding without lines"}]}`)})
	got := buf.String()
	want := strings.Join([]string{
		"schema rejected (declarative)",
		"  refused schema.sql line 3 [possible-rename]: the table public.new is added and public.old is dropped. If public.new is public.old renamed, keep its data: add the line below directly before public.new's CREATE TABLE",
		"      -- zentoris:renamed from=public.old",
		"  refused [unacknowledged-drop]: the step drops table public.old; acknowledge that by replacing the schema's allowDrops with the line below (it counts only for this parent version)",
		`      "allowDrops": {"from": "sha256:ab", "objects": ["table public.old"]}`,
		"  refused [not-expressible]: the compiled schema differs from the declared one: the diff engine cannot express the lines below; remove them",
		"      - COMMENT ON TABLE public.t IS 'x';",
		"      + COMMENT ON TABLE public.t IS 'y';",
		"      3 more lines left out of the report",
		"  refused [no-lines]: a finding without lines",
		"",
	}, "\n")
	if got != want {
		t.Errorf("report =\n%s\nwant\n%s", got, want)
	}
}

// A file's finding indents its lines four past the finding, as a set-level one does.
func TestPrintCompileReportIndentsAFilesFindingLines(t *testing.T) {
	var buf bytes.Buffer
	printCompileReport(&buf, &versionSchema{Status: "rejected", Report: json.RawMessage(
		`{"accepted":false,"lint":[],"omittedFindings":0,"refusals":[],"files":[
		  {"name":"0001.sql","refused":true,"destructive":false,"destructiveChanges":[],"hazards":[],"lint":[],
		   "refusals":[{"rule":"r","message":"m","lines":["x\u001b[2J y"]}]}]}`)})
	if want := "    refused [r]: m\n        x [2J y\n"; !strings.HasSuffix(buf.String(), want) {
		t.Errorf("report =\n%q\nwant it to end with\n%q", buf.String(), want)
	}
}
