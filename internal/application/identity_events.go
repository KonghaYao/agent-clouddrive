package application

import (
	"context"
	"errors"
	"log/slog"

	"github.com/agentclouddrive/agent-clouddrive/internal/ports"
	"github.com/jackc/pgx/v5"
)

// identityIssuerLogLimit bounds how many skipped issuers one sync may log.
const identityIssuerLogLimit = 8

// syncIdentityEvents 同时用于维护和分享入口；不能在维护尚未追平时接受旧分享。
// 只处理当前部署实际配置的 issuer。旧预览/其他部署遗留的 principal 不在本部署
// 的可验证信任边界内，跳过它们不能阻断分享。
func (s *Service) syncIdentityEvents(ctx context.Context) error {
	if s.Identity == nil && s.Config.BFFIssuer == "" {
		// v1 without an identity adapter is still a fail-closed configuration.
		return ports.ErrUnverified
	}
	source, ok := s.Identity.(ports.IdentityEventSource)
	rows, e := s.DB.Query(ctx, `SELECT DISTINCT issuer FROM principals ORDER BY issuer`)
	if e != nil {
		return e
	}
	var issuers []string
	for rows.Next() {
		var issuer string
		if e = rows.Scan(&issuer); e != nil {
			rows.Close()
			return e
		}
		issuers = append(issuers, issuer)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	configured := s.configuredIdentityIssuers()
	skipped := make([]string, 0, identityIssuerLogLimit)
	skippedCount := 0
	for _, issuer := range issuers {
		// Logto organization tokens are short-lived (5 minutes) and the token
		// signature/organization are checked on every request. There is no
		// Keycloak admin-event feed for this issuer, so do not block v2 shares
		// on a v1-only continuity mechanism.
		if s.Config.BFFIssuer != "" && issuer == s.Config.BFFIssuer {
			continue
		}
		if _, deployed := configured[issuer]; !deployed {
			skippedCount++
			if len(skipped) < identityIssuerLogLimit {
				skipped = append(skipped, issuer)
			}
			continue
		}
		if s.Identity == nil {
			// A Logto/BFF deployment verifies v2 tokens per request and has no
			// v1 event source; configured external issuers are likewise optional.
			if s.Config.BFFIssuer != "" {
				continue
			}
			return ports.ErrUnverified
		}
		if !ok {
			return ports.ErrUnverified
		}
		if e = s.syncIdentityIssuer(ctx, source, issuer); e != nil {
			if errors.Is(e, ports.ErrUnsupportedIssuer) {
				continue
			}
			return e
		}
	}
	if skippedCount > 0 {
		slog.Info("identity event sync skipped unconfigured issuers", "count", skippedCount, "issuers", skipped)
	}
	return nil
}

// configuredIdentityIssuers is the deployment's trust boundary for identity
// lifecycle events. It intentionally does not include issuers discovered only
// from the principals table.
func (s *Service) configuredIdentityIssuers() map[string]struct{} {
	out := map[string]struct{}{}
	add := func(issuer string) {
		if issuer != "" {
			out[issuer] = struct{}{}
		}
	}
	add(s.Config.OIDCIssuer)
	add(s.Config.BFFIssuer)
	for _, issuer := range s.Config.ExternalSpaceIssuers {
		add(issuer)
	}
	return out
}

// subjectStatus selects the authoritative adapter for an issuer and falls back
// to the local principal registry when this deployment has no live IdP for it.
// The fallback mirrors the v1 delegation wrapper and keeps legacy/external
// principals usable without weakening v1 verification.
func (s *Service) subjectStatus(ctx context.Context, issuer, subject string) (ports.SubjectStatus, error) {
	if identity := s.identityForIssuer(issuer); identity != nil {
		return identity.SubjectStatus(ctx, issuer, subject)
	}
	return s.localSubjectStatus(ctx, issuer, subject)
}

func (s *Service) localSubjectStatus(ctx context.Context, issuer, subject string) (ports.SubjectStatus, error) {
	if issuer == "" || subject == "" || len(issuer) > 512 || len(subject) > 256 {
		return ports.SubjectStatus{}, ports.ErrUnauthorized
	}
	var status string
	e := s.DB.QueryRow(ctx, `SELECT status FROM principals WHERE issuer=$1 AND subject=$2`, issuer, subject).Scan(&status)
	if errors.Is(e, pgx.ErrNoRows) {
		return ports.SubjectStatus{Enabled: false}, nil
	}
	if e != nil {
		return ports.SubjectStatus{}, e
	}
	return ports.SubjectStatus{Enabled: status == "active"}, nil
}

// subjectGroups never turns a missing external identity adapter into a share
// outage. Group-audience shares remain denied because the fallback is empty.
func (s *Service) subjectGroups(ctx context.Context, subject ports.Subject) ([]string, error) {
	if identity := s.identityForIssuer(subject.Issuer); identity != nil {
		return identity.Groups(ctx, subject.Issuer, subject.Subject)
	}
	status, e := s.localSubjectStatus(ctx, subject.Issuer, subject.Subject)
	if e != nil {
		return nil, e
	}
	if !status.Enabled {
		return nil, ports.ErrUnauthorized
	}
	return []string{}, nil
}

func (s *Service) syncIdentityIssuer(ctx context.Context, source ports.IdentityEventSource, issuer string) error {
	tx, e := s.DB.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('identity-events:'||$1,0))`, issuer); e != nil {
		return e
	}
	var anchor string
	e = tx.QueryRow(ctx, `SELECT anchor FROM identity_event_cursors WHERE source=$1 FOR UPDATE`, issuer).Scan(&anchor)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	batch, fetchErr := source.IdentityEvents(ctx, issuer, anchor)
	if errors.Is(fetchErr, ports.ErrUnsupportedIssuer) {
		// A trusted external issuer has no event feed. Skipping must not create a
		// synthetic gap or advance the local identity epoch.
		return ports.ErrUnsupportedIssuer
	}
	if fetchErr != nil || batch.Anchor == "" {
		batch.Events = nil // 未完成批次不能当作已验证事件提交。
		batch.Continuous = false
		batch.Anchor = "unverified"
	}
	gap := !batch.Continuous
	if gap && anchor != "unverified" {
		// 初次接入、事件清理/丢失或设置不可信均无法证明旧授权连续性。
		if _, e = tx.Exec(ctx, `UPDATE principals SET identity_epoch=identity_epoch+1 WHERE issuer=$1`, issuer); e != nil {
			return e
		}
	}
	for _, event := range batch.Events {
		if event.ID == "" || event.Time.IsZero() {
			return ports.ErrIntegrity
		}
		result, err := tx.Exec(ctx, `INSERT INTO identity_events(source,event_id,subject,disabled,occurred_at) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, issuer, event.ID, event.Subject, event.Disable, event.Time)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 1 && event.Disable {
			if _, e = tx.Exec(ctx, `UPDATE principals SET identity_epoch=identity_epoch+1 WHERE issuer=$1 AND (subject=$2 OR $2='')`, issuer, event.Subject); e != nil {
				return e
			}
		}
	}
	_, e = tx.Exec(ctx, `INSERT INTO identity_event_cursors(source,anchor,gap_count) VALUES($1,$2,$3) ON CONFLICT(source) DO UPDATE SET anchor=excluded.anchor,updated_at=now(),gap_count=identity_event_cursors.gap_count+excluded.gap_count`, issuer, batch.Anchor, boolInt(gap))
	if e != nil {
		return e
	}
	if e = tx.Commit(ctx); e != nil {
		return e
	}
	if fetchErr != nil {
		return fetchErr
	}
	if batch.Anchor == "unverified" {
		return ports.ErrUnverified
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
