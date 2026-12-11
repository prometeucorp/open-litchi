package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"testing"
	"time"
)

func TestRPCConnCallAndNotify(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	srv := NewRPCConn(c1)
	cli := NewRPCConn(c2)

	notifyCh := make(chan string, 1)
	srv.Handle("ping", func(ctx context.Context, params json.RawMessage) (any, error) {
		var in map[string]string
		if err := json.Unmarshal(params, &in); err != nil {
			return nil, err
		}
		return map[string]string{"echo": in["msg"]}, nil
	})
	srv.Handle("note", func(ctx context.Context, params json.RawMessage) (any, error) {
		var in string
		_ = json.Unmarshal(params, &in)
		notifyCh <- in
		return nil, nil
	})

	go srv.Serve()
	go cli.Serve()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var out map[string]string
	if err := cli.Call(ctx, "ping", map[string]string{"msg": "hello"}, &out); err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if out["echo"] != "hello" {
		t.Fatalf("expected echo=hello, got %v", out)
	}

	if err := cli.Notify("note", "async-event"); err != nil {
		t.Fatalf("Notify failed: %v", err)
	}
	select {
	case got := <-notifyCh:
		if got != "async-event" {
			t.Fatalf("expected async-event, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for notification")
	}
}

func TestStreamHeaderDoesNotOverRead(t *testing.T) {
	var buf bytes.Buffer
	want := StreamHeader{Kind: StreamTCPDial, SessionID: "s-1", Target: "127.0.0.1:5900"}
	if err := WriteStreamHeader(&buf, want); err != nil {
		t.Fatalf("WriteStreamHeader: %v", err)
	}
	rawPayload := []byte("RFB 003.008\n\x00\x01\xff")
	buf.Write(rawPayload)

	got, err := ReadStreamHeader(&buf)
	if err != nil {
		t.Fatalf("ReadStreamHeader: %v", err)
	}
	if got.Kind != want.Kind || got.Target != want.Target || got.SessionID != want.SessionID {
		t.Fatalf("header mismatch: got %+v want %+v", got, want)
	}
	rest, err := io.ReadAll(&buf)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(rest, rawPayload) {
		t.Fatalf("remaining payload corrupted: got %x want %x", rest, rawPayload)
	}
}
