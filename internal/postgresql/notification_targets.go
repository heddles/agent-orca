/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package postgresql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Operational notice events stored in tenant_notification_targets.
const (
	NoticeEventApprovals = "approvals"
	NoticeEventWorkflows = "workflows"
)

// Delivery modes stored in tenant_notification_targets.
const (
	NoticeModeOff     = "off"
	NoticeModeChat    = "chat"
	NoticeModeChannel = "channel"
)

// TenantNotificationTarget is an administrator's UI override for where a
// tenant's operational notices (approvals or workflow completions) are sent
// (table tenant_notification_targets). It takes precedence over TenantConfig
// spec.notifications.{approvals,workflows} and the legacy webhook fallback.
type TenantNotificationTarget struct {
	TenantID    string
	Event       string
	Mode        string
	ChatKind    string
	ChatApp     string
	ChannelID   string
	ChannelName string
	UserID      string
	UserName    string
	ChannelRef  string
	SetBy       string
	SetAt       time.Time
}

const tenantNotificationTargetCols = `tenant_id, event, mode, chat_kind, chat_app, channel_id, channel_name, user_id, user_name, channel_ref, set_by, set_at`

func scanTenantNotificationTarget(row interface{ Scan(...any) error }) (TenantNotificationTarget, error) {
	var t TenantNotificationTarget
	err := row.Scan(
		&t.TenantID, &t.Event, &t.Mode,
		&t.ChatKind, &t.ChatApp, &t.ChannelID, &t.ChannelName,
		&t.UserID, &t.UserName, &t.ChannelRef,
		&t.SetBy, &t.SetAt,
	)
	return t, err
}

// SaveTenantNotificationTarget stores a tenant's override for event, replacing
// any earlier override.
func (s *Store) SaveTenantNotificationTarget(ctx context.Context, t TenantNotificationTarget) error {
	err := s.scoped(ctx, func(tx dbtx, scope string) error {
		tenant, err := rowTenant(scope, t.TenantID)
		if err != nil {
			return err
		}
		if tenant == "" {
			return ErrNoTenantScope
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO tenant_notification_targets (
				tenant_id, event, mode, chat_kind, chat_app,
				channel_id, channel_name, user_id, user_name,
				channel_ref, set_by
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (tenant_id, event) DO UPDATE SET
				mode = EXCLUDED.mode,
				chat_kind = EXCLUDED.chat_kind,
				chat_app = EXCLUDED.chat_app,
				channel_id = EXCLUDED.channel_id,
				channel_name = EXCLUDED.channel_name,
				user_id = EXCLUDED.user_id,
				user_name = EXCLUDED.user_name,
				channel_ref = EXCLUDED.channel_ref,
				set_by = EXCLUDED.set_by,
				set_at = now()`,
			tenant, t.Event, t.Mode, t.ChatKind, t.ChatApp,
			t.ChannelID, t.ChannelName, t.UserID, t.UserName,
			t.ChannelRef, t.SetBy)
		return err
	})
	if err != nil {
		return fmt.Errorf("saving notification target: %w", err)
	}
	return nil
}

// GetTenantNotificationTarget reads one tenant's override for event; found is
// false when none is stored.
func (s *Store) GetTenantNotificationTarget(ctx context.Context, tenantID, event string) (t TenantNotificationTarget, found bool, err error) {
	err = s.scoped(ctx, func(tx dbtx, scope string) error {
		var serr error
		t, serr = scanTenantNotificationTarget(tx.QueryRowContext(ctx, `
			SELECT `+tenantNotificationTargetCols+` FROM tenant_notification_targets
			WHERE ($1::text = '*' OR tenant_id = $1) AND tenant_id = $2 AND event = $3`,
			scope, tenantID, event))
		if errors.Is(serr, sql.ErrNoRows) {
			return nil
		}
		found = serr == nil
		return serr
	})
	if err != nil {
		return TenantNotificationTarget{}, false, fmt.Errorf("reading notification target: %w", err)
	}
	return t, found, nil
}

// ListTenantNotificationTargets returns all saved overrides for tenantID
// visible to the call's scope.
func (s *Store) ListTenantNotificationTargets(ctx context.Context, tenantID string) ([]TenantNotificationTarget, error) {
	var out []TenantNotificationTarget
	err := s.scoped(ctx, func(tx dbtx, scope string) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+tenantNotificationTargetCols+` FROM tenant_notification_targets
			WHERE ($1::text = '*' OR tenant_id = $1) AND ($2::text = '' OR tenant_id = $2)
			ORDER BY event`,
			scope, tenantID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			t, err := scanTenantNotificationTarget(rows)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("listing notification targets: %w", err)
	}
	return out, nil
}

// DeleteTenantNotificationTarget removes one tenant's override for event and
// reports whether a row was removed.
func (s *Store) DeleteTenantNotificationTarget(ctx context.Context, tenantID, event string) (bool, error) {
	var n int64
	err := s.scoped(ctx, func(tx dbtx, scope string) error {
		res, err := tx.ExecContext(ctx, `
			DELETE FROM tenant_notification_targets
			WHERE ($1::text = '*' OR tenant_id = $1) AND tenant_id = $2 AND event = $3`,
			scope, tenantID, event)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	if err != nil {
		return false, fmt.Errorf("removing notification target: %w", err)
	}
	return n > 0, nil
}
