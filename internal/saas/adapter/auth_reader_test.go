package adapter

import (
	"context"
	"errors"
	"testing"

	"github.com/wjsoj/CPA-Claude/internal/saas/db"
)

func TestAuthReaderIndependentOfBusyWriterAndHonorsRevocation(t *testing.T) {
	f := newSvcFixture(t, nil)
	ctx := context.Background()
	reader, err := db.OpenReadOnly(f.store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	a := &Adapter{DB: f.store, AuthReader: reader}
	f.store.SetMaxOpenConns(1)
	tx, err := f.store.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE user_tokens SET disabled=1 WHERE id=?", f.tokID); err != nil {
		t.Fatal(err)
	}
	info, ok, err := a.LookupCtx(ctx, f.token)
	if err != nil || !ok || info.Disabled || info.TokenID != f.tokID {
		t.Fatalf("lookup while writer occupied: found=%v disabled=%v err=%v", ok, info.Disabled, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	info, ok, err = a.LookupCtx(ctx, f.token)
	if err != nil || !ok || !info.Disabled {
		t.Fatalf("revocation: found=%v disabled=%v err=%v", ok, info.Disabled, err)
	}
	if _, ok, err = a.LookupCtx(ctx, "absent"); ok || err != nil {
		t.Fatalf("absent: found=%v err=%v", ok, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok, err = a.LookupCtx(canceled, f.token); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: found=%v err=%v", ok, err)
	}
}

func TestIdentitySnapshotLegacyWorkspaceAndMembership(t *testing.T) {
	f := newSvcFixture(t, nil)
	a := &Adapter{DB: f.store}
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := f.store.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE user_tokens SET workspace_id=0, groups=? WHERE id=?", `["second","first"]`, f.tokID)
	exec("UPDATE users SET personal_workspace_id=0 WHERE id=?", f.userID)
	i, ok, err := a.LookupCtx(ctx, f.token)
	if err != nil || !ok || i.WorkspaceID != f.wsID || i.BalanceUSD != 20 || len(i.Groups) != 2 || i.Groups[0] != "second" {
		t.Fatalf("legacy workspace resolution failed: found=%v err=%v", ok, err)
	}
	w, err := f.store.CreateEnterpriseWorkspace(ctx, "test", 10, 100, 0.3, 0.05, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	exec("UPDATE user_tokens SET workspace_id=? WHERE id=?", w.ID, f.tokID)
	exec("DELETE FROM workspace_members WHERE workspace_id=? AND user_id=?", w.ID, f.userID)
	i, ok, err = a.LookupByTokenID(ctx, f.tokID)
	if err != nil || !ok || !i.Disabled || i.WorkspaceID != w.ID || i.WorkspaceDailyCap != 10 || i.WorkspaceMonthlyCap != 100 {
		t.Fatalf("enterprise membership resolution failed: found=%v err=%v", ok, err)
	}
	exec("UPDATE user_tokens SET workspace_id=? WHERE id=?", w.ID+1000, f.tokID)
	_, ok, err = a.LookupCtx(ctx, f.token)
	if err == nil || ok {
		t.Fatal("invalid wallet reference must fail closed as a lookup error")
	}
}
