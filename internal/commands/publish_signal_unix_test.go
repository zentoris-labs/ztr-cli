//go:build unix

package commands

import (
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A real SIGINT reaches the command's handler: the wait stops and the result is still printed.
func TestServicePublishSigintWhileWaiting(t *testing.T) {
	shortSchemaWait(t, time.Hour, time.Hour)
	d, _ := schemaServer(t, "compiling", func(w http.ResponseWriter) {
		io.WriteString(w, compilingBody)
		go func() {
			time.Sleep(20 * time.Millisecond)
			_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		}()
	})
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, _, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err == nil || !strings.HasPrefix(err.Error(), "interrupted while waiting for the schema compile") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out, `"versionId": "ver-1"`) {
		t.Errorf("stdout = %s", out)
	}
}

// Publish catches a signal only while it waits for the schema compile: one during the POST
// of a version without a schema goes to whatever handles it outside the command (here the
// test's own handler, without it the default), and the publish completes.
func TestServicePublishLeavesASignalDuringThePostAlone(t *testing.T) {
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, os.Interrupt)
	defer signal.Stop(caught)
	d, _ := apiDeps(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/container-registry/resolve-image":
			io.WriteString(w, `{"digest":"sha256:deadbeef"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/services/svc_1/versions":
			_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
			<-caught
			time.Sleep(50 * time.Millisecond) // time for a handler in publish to cancel the request
			io.WriteString(w, `{"id":"ver-1","track":"v1","versionNumber":7}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	file := writeFixture(t, "leaf.json", definitionFixture)

	out, _, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1", "--var", "commit=abc123")
	if err != nil {
		t.Fatalf("err = %v, want the publish to complete", err)
	}
	if !strings.Contains(out, `"versionId": "ver-1"`) {
		t.Errorf("stdout = %s", out)
	}
}
