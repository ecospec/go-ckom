//go:build e2e

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func TestClickHouse(t *testing.T) {
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to test against ClickHouse")
	}
	endpoint := os.Getenv("CKOM_E2E_HTTP_URL")
	if endpoint == "" {
		t.Fatal("CKOM_E2E_HTTP_URL is required when CKOM_E2E=1")
	}
	cfg := ckom.Config{
		Protocol: ckom.ProtocolHTTP,
		Host:     endpoint,
		Database: "default",
		Auth: ckom.Auth{
			Username: os.Getenv("CKOM_E2E_USER"),
			Password: os.Getenv("CKOM_E2E_PASSWORD"),
		},
		DisableProxy:   true,
		RequestTimeout: 30 * time.Second,
	}
	admin, err := ckom.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Errorf("close admin client: %v", err)
		}
	})

	dbName := fmt.Sprintf("ckom_ex_bluesky_events_%d", time.Now().UnixNano())
	if err := admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", cksql.Identifier(dbName))); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", cksql.Identifier(dbName), " SYNC")); err != nil {
			t.Errorf("drop database %s: %v", dbName, err)
		}
	})

	cfg.Database = dbName
	cfg.Settings = exampleSettings()
	client, err := ckom.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Errorf("close example client: %v", err)
		}
	})
	if err := run(t.Context(), client); err != nil {
		t.Fatal(err)
	}

	summary, err := summarizeEvents(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	wantCounts := []collectionCount{
		{"app.bsky.feed.like", 2, 2},
		{"app.bsky.feed.post", 2, 2},
		{"app.bsky.graph.follow", 1, 1},
	}
	if !slices.Equal(summary.ByCollection, wantCounts) {
		t.Errorf("collection counts = %+v, want %+v", summary.ByCollection, wantCounts)
	}

	wantPosts := []struct {
		did    string
		timeUS uint64
		text   string
		commit string
	}{
		{"did:plc:alice", 1732206349000167, "hello",
			`{"collection":"app.bsky.feed.post","operation":"create","record":{"langs":["en"],"text":"hello"},"rev":"rev-1732206349000167"}`},
		{"did:plc:carol", 1732206352000000, "bonjour",
			`{"collection":"app.bsky.feed.post","operation":"create","record":{"langs":["fr"],"text":"bonjour"},"rev":"rev-1732206352000000"}`},
	}
	if len(summary.Posts) != len(wantPosts) {
		t.Fatalf("posts = %+v, want %d", summary.Posts, len(wantPosts))
	}
	for i, post := range summary.Posts {
		want := wantPosts[i]
		if post.DID != want.did || post.TimeUS != want.timeUS || post.Text != want.text {
			t.Errorf("post %d = %+v, want DID %s, time %d, and text %q", i, post, want.did, want.timeUS, want.text)
		}
		var actualCommit, expectedCommit map[string]any
		if err := json.Unmarshal(post.Commit.Bytes(), &actualCommit); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want.commit), &expectedCommit); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(actualCommit, expectedCommit) {
			t.Errorf("post %d commit = %s, want %s", i, post.Commit, want.commit)
		}
	}
}
