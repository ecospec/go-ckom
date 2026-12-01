//go:build e2e

package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/MunMunMiao/go-ckom"
	"github.com/MunMunMiao/go-ckom/cksql"
)

func openE2E(t *testing.T) *ckom.Client {
	t.Helper()
	if os.Getenv("CKOM_E2E") != "1" {
		t.Skip("set CKOM_E2E=1 to run against ClickHouse")
	}
	host := os.Getenv("CKOM_E2E_HTTP_URL")
	if host == "" {
		t.Fatal("CKOM_E2E_HTTP_URL is required when CKOM_E2E=1")
	}
	cfg := ckom.Config{
		Host: host, Database: "default", DisableProxy: true, RequestTimeout: 30 * time.Second,
		Auth: ckom.Auth{Username: os.Getenv("CKOM_E2E_USER"), Password: os.Getenv("CKOM_E2E_PASSWORD")},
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

	dbName := fmt.Sprintf("ckom_ex_support_tickets_%d", time.Now().UnixNano())
	var client *ckom.Client
	if err := admin.ExecFragment(t.Context(), cksql.Build("CREATE DATABASE ", cksql.Identifier(dbName))); err != nil {
		t.Fatalf("create database: %v", err)
	}
	t.Cleanup(func() {
		if client != nil {
			if err := client.Close(); err != nil {
				t.Errorf("close example client: %v", err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := admin.ExecFragment(ctx, cksql.Build("DROP DATABASE IF EXISTS ", cksql.Identifier(dbName), " SYNC")); err != nil {
			t.Errorf("drop database: %v", err)
		}
	})

	cfg.Database, cfg.Settings = dbName, exampleSettings()
	client, err = ckom.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestSupportTicketsE2E(t *testing.T) {
	client := openE2E(t)
	if err := run(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	err := withTickets(t.Context(), client, func(ctx context.Context, session *ckom.Session) error {
		statuses := []string{"new", "open"}
		want := []queueRow{
			{102, "new", "urgent", "ben@example.com", "enterprise"},
			{105, "open", "urgent", "eve@example.com", "free"},
			{101, "open", "normal", "ana@example.com", "team"},
		}
		got, err := queryTickets(ctx, session, statuses)
		if err != nil {
			return err
		}
		if !slices.Equal(got, want) {
			t.Errorf("queue = %+v, want %+v", got, want)
		}

		count, err := ckom.From(tickets).CountRows().One(ctx, session)
		if err != nil {
			return err
		}
		if count != 5 {
			t.Errorf("seeded ticket count = %d, want 5", count)
		}
		orderedStatuses, err := ckom.From(tickets).OrderBy(ckom.Asc(status), ckom.Asc(ticketID)).
			Select1(status).All(ctx, session)
		if err != nil {
			return err
		}
		if want := []string{"new", "open", "open", "pending", "solved"}; !slices.Equal(orderedStatuses, want) {
			t.Errorf("status order = %v, want %v", orderedStatuses, want)
		}

		if err := insertTickets(ctx, session,
			ticketInput{106, "open", "high", "fay@example.com", `{"plan":"team","seats":3}`},
			ticketInput{4_294_967_295, "new", "low", "gus@example.com", `{"plan":"free","seats":1}`},
		); err != nil {
			return err
		}
		got, err = queryTickets(ctx, session, statuses)
		if err != nil {
			return err
		}
		want = []queueRow{
			want[0], want[1], {106, "open", "high", "fay@example.com", "team"}, want[2],
			{4_294_967_295, "new", "low", "gus@example.com", "free"},
		}
		if !slices.Equal(got, want) {
			t.Errorf("full priority order = %+v, want %+v", got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
