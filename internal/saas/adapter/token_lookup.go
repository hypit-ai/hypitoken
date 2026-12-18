package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/wjsoj/CPA-Claude/internal/server"
)

// Read the billing identity from one WAL snapshot. LEFT JOIN preserves the
// distinction between an unknown key and an existing key with broken references.
const tokenIdentitySQL = `SELECT t.id, u.id, u.email, t.name, COALESCE(NULLIF(w.group_id,0),u.group_id),
 w.balance_usd, t.max_concurrent, t.rpm, t.daily_usd_cap, t.monthly_usd_cap,
 (t.disabled OR u.disabled OR w.disabled OR (w.type='enterprise' AND m.id IS NULL)),
 t.groups, w.id, w.daily_usd_cap, w.monthly_usd_cap, COALESCE(m.monthly_usd_cap,0),
 t.admin_monthly_cap, w.claude_multiplier, w.codex_multiplier
 FROM user_tokens AS t
 LEFT JOIN users AS u ON u.id=t.user_id
 LEFT JOIN workspaces AS w ON w.id=COALESCE(NULLIF(t.workspace_id,0), NULLIF(u.personal_workspace_id,0),
   (SELECT legacy.id FROM workspaces AS legacy WHERE legacy.created_by=u.id AND legacy.type='personal' ORDER BY legacy.id LIMIT 1))
 LEFT JOIN workspace_members AS m ON m.workspace_id=w.id AND m.user_id=u.id`

func (a *Adapter) LookupCtx(ctx context.Context, token string) (server.SaaSTokenInfo, bool, error) {
	return a.lookupIdentity(ctx, tokenIdentitySQL+" WHERE t.token=?", token)
}

func (a *Adapter) LookupByTokenID(ctx context.Context, id int64) (server.SaaSTokenInfo, bool, error) {
	if id <= 0 {
		return server.SaaSTokenInfo{}, false, nil
	}
	return a.lookupIdentity(ctx, tokenIdentitySQL+" WHERE t.id=?", id)
}

func (a *Adapter) lookupIdentity(ctx context.Context, query string, key any) (server.SaaSTokenInfo, bool, error) {
	start := time.Now()
	conn, err := a.authStore().Conn(ctx)
	if err != nil {
		return server.SaaSTokenInfo{}, false, fmt.Errorf("acquiring auth reader after %s: %w", time.Since(start), err)
	}
	defer conn.Close()
	acquired := time.Now()
	var i server.SaaSTokenInfo
	var groups string
	err = conn.QueryRowContext(ctx, query, key).Scan(&i.TokenID, &i.UserID, &i.Email, &i.Name, &i.GroupID,
		&i.BalanceUSD, &i.MaxConcurrent, &i.RPM, &i.DailyUSDCap, &i.MonthlyUSDCap, &i.Disabled, &groups,
		&i.WorkspaceID, &i.WorkspaceDailyCap, &i.WorkspaceMonthlyCap, &i.MemberMonthlyCap, &i.AdminMonthlyCap,
		&i.ClaudeMultiplier, &i.CodexMultiplier)
	if errors.Is(err, sql.ErrNoRows) {
		return server.SaaSTokenInfo{}, false, nil
	}
	if err != nil {
		return server.SaaSTokenInfo{}, false, fmt.Errorf("identity query (acquire %s, query %s): %w", acquired.Sub(start), time.Since(acquired), err)
	}
	if groups != "" && json.Unmarshal([]byte(groups), &i.Groups) != nil {
		i.Groups = nil
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		log.Warnf("slow successful auth read: acquire=%s query=%s", acquired.Sub(start), time.Since(acquired))
	}
	return i, true, nil
}
