//go:build integration

package migrations_test

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestMigration0240_GoodsHandoversUpDownUp(t *testing.T) {
	ctx := context.Background()
	conn := connectDB(t)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	body, err := os.ReadFile("sql/0240_goods_handovers.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, ok := strings.Cut(string(body), "-- +goose Down")
	if !ok {
		t.Fatal("migration has no Down section")
	}
	_, up, ok = strings.Cut(up, "-- +goose Up")
	if !ok {
		t.Fatal("migration has no Up section")
	}
	if _, err := tx.Exec(ctx, down); err != nil {
		t.Fatalf("initial Down: %v", err)
	}
	if _, err := tx.Exec(ctx, up); err != nil {
		t.Fatalf("Up: %v", err)
	}
	if _, err := tx.Exec(ctx, down); err != nil {
		t.Fatalf("Down: %v", err)
	}
	if _, err := tx.Exec(ctx, up); err != nil {
		t.Fatalf("Up after Down: %v", err)
	}
}
