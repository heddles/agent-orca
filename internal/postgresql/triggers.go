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
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Limits of a webhook trigger.
const (
	DefaultTriggerRatePerMin = 30
	MaxTriggerRatePerMin     = 600
	MaxTriggersPerAgent      = 20
	maxTriggerNameLen        = 80
	maxTriggerPathLen        = 200
	triggerIDPrefix          = "trg_"
)

var (
	// ErrTriggerNotFound: no trigger with that id in the call's scope.
	ErrTriggerNotFound = errors.New("trigger not found")
	// ErrInvalidTrigger: a trigger the table would not take.
	ErrInvalidTrigger = errors.New("invalid trigger")
	// ErrTriggerExists: the agent already has a trigger with that name.
	ErrTriggerExists = errors.New("the agent already has a trigger with that name")
	// ErrTooManyTriggers: the agent is at MaxTriggersPerAgent.
	ErrTooManyTriggers = errors.New("the agent has the most triggers it may have")
)

// Trigger targets, auth modes and protocols (migration 0030).
const (
	TriggerTargetAgent    = "agent"
	TriggerTargetWorkflow = "workflow"

	TriggerAuthHMAC             = "hmac"
	TriggerAuthBearer           = "bearer"
	TriggerAuthStandardWebhooks = "standard_webhooks"

	TriggerProtocolRaw         = "raw"
	TriggerProtocolCloudEvents = "cloudevents"

	// DeliveryRetention is how long a delivery id is remembered for de-duplication.
	DeliveryRetention = 24 * time.Hour
)

// Trigger is a webhook trigger (table triggers, migrations 0018 and 0030).
type Trigger struct {
	// ID is the public id in the hook URL.
	ID        string `json:"id"`
	TenantID  string `json:"tenantId,omitempty"`
	Namespace string `json:"namespace"`
	// Agent is the agent a run is started for. Empty for a workflow trigger.
	Agent string `json:"agent"`
	Name  string `json:"name"`
	// TargetKind is "agent" (default) or "workflow".
	TargetKind string `json:"targetKind"`
	// WorkflowTemplate and TargetParam name the AgentWorkflow template a workflow
	// trigger starts and the parameter that receives the alert.
	WorkflowTemplate string `json:"workflowTemplate,omitempty"`
	TargetParam      string `json:"targetParam,omitempty"`
	// AuthMode is hmac (default), bearer or standard_webhooks.
	AuthMode string `json:"authMode"`
	// Protocol is raw (default) or cloudevents.
	Protocol string `json:"protocol"`
	// Preset is the vendor guide the setup screen showed (elastic, alertmanager, ...).
	Preset string `json:"preset"`
	// SigningKey is what a request is verified with: hex(sha256(secret)) for hmac and
	// bearer, the base64 key behind the whsec_ secret for standard_webhooks. It is
	// never sent to a browser.
	SigningKey string `json:"-"`
	// InputPath is an optional dotted path into the JSON body (issue.title);
	// empty means the raw body is the input.
	InputPath string `json:"inputPath"`
	// RateLimitPerMin caps the requests per minute of this trigger.
	RateLimitPerMin int        `json:"rateLimitPerMin"`
	Enabled         bool       `json:"enabled"`
	CreatedBy       string     `json:"createdBy"`
	CreatedAt       time.Time  `json:"createdAt"`
	LastFiredAt     *time.Time `json:"lastFiredAt,omitempty"`
	FireCount       int64      `json:"fireCount"`
	// RefusedCount counts requests that failed authentication; LastAuthError says why
	// the latest one did.
	RefusedCount    int64      `json:"refusedCount"`
	LastAuthError   string     `json:"lastAuthError,omitempty"`
	LastAuthErrorAt *time.Time `json:"lastAuthErrorAt,omitempty"`
}

// Normalize fills in the defaults of a trigger made before migration 0030.
func (t *Trigger) Normalize() {
	if t.TargetKind == "" {
		t.TargetKind = TriggerTargetAgent
	}
	if t.AuthMode == "" {
		t.AuthMode = TriggerAuthHMAC
	}
	if t.Protocol == "" {
		t.Protocol = TriggerProtocolRaw
	}
	if t.Preset == "" {
		t.Preset = "generic"
	}
}

// NewTriggerCredentials makes a public trigger id and a secret for AgentOrca's HMAC
// signature. Only the id and SigningKeyFor(secret) are stored.
func NewTriggerCredentials() (id, secret string, err error) {
	var b [48]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	return triggerIDPrefix + hex.EncodeToString(b[:16]), "whsec_" + hex.EncodeToString(b[16:]), nil
}

// NewTriggerCredentialsFor makes the id, the secret to show once and the key to store
// for an auth mode.
//
//   - hmac: as NewTriggerCredentials.
//   - bearer: secret "orca_wh_<hex>"; the key is hex(sha256(secret)), compared with
//     the hash of the presented token.
//   - standard_webhooks: secret "whsec_<base64 key>", as the Standard Webhooks
//     libraries expect; the stored key is that base64 text.
func NewTriggerCredentialsFor(mode string) (id, secret, key string, err error) {
	switch mode {
	case "", TriggerAuthHMAC:
		id, secret, err = NewTriggerCredentials()
		return id, secret, SigningKeyFor(secret), err
	case TriggerAuthBearer:
		var b [48]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", "", "", err
		}
		secret = "orca_wh_" + hex.EncodeToString(b[16:])
		return triggerIDPrefix + hex.EncodeToString(b[:16]), secret, SigningKeyFor(secret), nil
	case TriggerAuthStandardWebhooks:
		var b [48]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", "", "", err
		}
		key = base64.StdEncoding.EncodeToString(b[16:])
		return triggerIDPrefix + hex.EncodeToString(b[:16]), "whsec_" + key, key, nil
	}
	return "", "", "", fmt.Errorf("%w: authMode must be hmac, bearer or standard_webhooks", ErrInvalidTrigger)
}

// SigningKeyFor is the key a sender signs with for a secret: hex(sha256(secret)).
func SigningKeyFor(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// ValidTriggerID reports whether id has the shape NewTriggerCredentials makes.
func ValidTriggerID(id string) bool {
	rest, ok := strings.CutPrefix(id, triggerIDPrefix)
	if !ok || len(rest) != 32 {
		return false
	}
	_, err := hex.DecodeString(rest)
	return err == nil
}

// Validate reports why t cannot be stored.
func (t Trigger) Validate() error {
	t.Normalize()
	switch {
	case t.TargetKind != TriggerTargetAgent && t.TargetKind != TriggerTargetWorkflow:
		return fmt.Errorf("%w: targetKind must be agent or workflow", ErrInvalidTrigger)
	case t.Namespace == "":
		return fmt.Errorf("%w: a trigger belongs to a namespace", ErrInvalidTrigger)
	case t.TargetKind == TriggerTargetAgent && !evalObjectNameRe.MatchString(t.Agent):
		return fmt.Errorf("%w: a trigger belongs to a namespace and an agent", ErrInvalidTrigger)
	case t.TargetKind == TriggerTargetWorkflow && (!evalObjectNameRe.MatchString(t.WorkflowTemplate) || t.Agent != ""):
		return fmt.Errorf("%w: a workflow trigger names a workflow template and no agent", ErrInvalidTrigger)
	case t.TargetKind == TriggerTargetWorkflow && !workflowParamRe.MatchString(t.TargetParam):
		return fmt.Errorf("%w: a workflow trigger names the parameter that receives the alert", ErrInvalidTrigger)
	case t.AuthMode != TriggerAuthHMAC && t.AuthMode != TriggerAuthBearer && t.AuthMode != TriggerAuthStandardWebhooks:
		return fmt.Errorf("%w: authMode must be hmac, bearer or standard_webhooks", ErrInvalidTrigger)
	case t.Protocol != TriggerProtocolRaw && t.Protocol != TriggerProtocolCloudEvents:
		return fmt.Errorf("%w: protocol must be raw or cloudevents", ErrInvalidTrigger)
	case len(t.Preset) > 40:
		return fmt.Errorf("%w: preset is at most 40 characters", ErrInvalidTrigger)
	case strings.TrimSpace(t.Name) == "" || len(t.Name) > maxTriggerNameLen:
		return fmt.Errorf("%w: name is required and at most %d characters", ErrInvalidTrigger, maxTriggerNameLen)
	case len(t.InputPath) > maxTriggerPathLen:
		return fmt.Errorf("%w: inputPath is at most %d characters", ErrInvalidTrigger, maxTriggerPathLen)
	case t.RateLimitPerMin < 1 || t.RateLimitPerMin > MaxTriggerRatePerMin:
		return fmt.Errorf("%w: rateLimitPerMin must be between 1 and %d", ErrInvalidTrigger, MaxTriggerRatePerMin)
	case !ValidTriggerID(t.ID) || t.SigningKey == "":
		return fmt.Errorf("%w: id and signing key are required", ErrInvalidTrigger)
	case t.CreatedBy == "":
		return fmt.Errorf("%w: created by is required", ErrInvalidTrigger)
	}
	return nil
}

var workflowParamRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*$`)

const triggerCols = `t.id, t.tenant_id, t.namespace, t.agent, t.name, t.secret_hash, t.input_path, t.rate_limit_per_min,
	t.enabled, t.created_by, t.created_at, t.last_fired_at, t.fire_count,
	t.target_kind, t.workflow_template, t.target_param, t.auth_mode, t.protocol, t.preset,
	t.refused_count, t.last_auth_error, t.last_auth_error_at`

func scanTrigger(row interface{ Scan(...any) error }) (Trigger, error) {
	var t Trigger
	var fired, authErrAt sql.NullTime
	err := row.Scan(&t.ID, &t.TenantID, &t.Namespace, &t.Agent, &t.Name, &t.SigningKey, &t.InputPath, &t.RateLimitPerMin,
		&t.Enabled, &t.CreatedBy, &t.CreatedAt, &fired, &t.FireCount,
		&t.TargetKind, &t.WorkflowTemplate, &t.TargetParam, &t.AuthMode, &t.Protocol, &t.Preset,
		&t.RefusedCount, &t.LastAuthError, &authErrAt)
	if fired.Valid {
		v := fired.Time
		t.LastFiredAt = &v
	}
	if authErrAt.Valid {
		v := authErrAt.Time
		t.LastAuthErrorAt = &v
	}
	return t, err
}

func triggerNotFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTriggerNotFound
	}
	return err
}

func wrapTrigger(what string, err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{ErrTriggerNotFound, ErrInvalidTrigger, ErrTriggerExists, ErrTooManyTriggers, ErrNoTenantScope} {
		if errors.Is(err, sentinel) {
			return err
		}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// CreateTrigger stores a trigger under the call's tenant.
func (s *Store) CreateTrigger(ctx context.Context, t Trigger) (Trigger, error) {
	t.Normalize()
	if err := t.Validate(); err != nil {
		return Trigger{}, err
	}
	var out Trigger
	err := s.scoped(ctx, func(tx dbtx, scope string) error {
		tenant, err := rowTenant(scope, t.TenantID)
		if err != nil {
			return err
		}
		if tenant == "" {
			return ErrNoTenantScope
		}
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT count(*) FROM triggers WHERE tenant_id = $1 AND namespace = $2 AND target_kind = $3 AND agent = $4 AND workflow_template = $5`,
			tenant, t.Namespace, t.TargetKind, t.Agent, t.WorkflowTemplate).Scan(&n); err != nil {
			return err
		}
		if n >= MaxTriggersPerAgent {
			return ErrTooManyTriggers
		}
		var dup bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM triggers WHERE tenant_id = $1 AND namespace = $2 AND target_kind = $3 AND agent = $4 AND workflow_template = $5 AND name = $6)`,
			tenant, t.Namespace, t.TargetKind, t.Agent, t.WorkflowTemplate, t.Name).Scan(&dup); err != nil {
			return err
		}
		if dup {
			return ErrTriggerExists
		}
		out, err = scanTrigger(tx.QueryRowContext(ctx, `
			INSERT INTO triggers AS t (id, tenant_id, namespace, agent, name, secret_hash, input_path, rate_limit_per_min, created_by,
				target_kind, workflow_template, target_param, auth_mode, protocol, preset)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			RETURNING `+triggerCols,
			t.ID, tenant, t.Namespace, t.Agent, t.Name, t.SigningKey, t.InputPath, t.RateLimitPerMin, t.CreatedBy,
			t.TargetKind, t.WorkflowTemplate, t.TargetParam, t.AuthMode, t.Protocol, t.Preset))
		return err
	})
	if err != nil {
		return Trigger{}, wrapTrigger("creating the trigger", err)
	}
	return out, nil
}

// ListTriggers returns the triggers of a namespace, optionally of one agent,
// oldest first. The platform scope sees every tenant's.
func (s *Store) ListTriggers(ctx context.Context, namespaces []string, agent string) ([]Trigger, error) {
	out := []Trigger{}
	err := s.scoped(ctx, func(tx dbtx, scope string) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+triggerCols+` FROM triggers t
			WHERE ($1::text = '*' OR t.tenant_id = $1)
			  AND (cardinality($2::text[]) = 0 OR t.namespace = ANY($2))
			  AND ($3 = '' OR t.agent = $3)
			ORDER BY t.created_at, t.id`, scope, pgTextArray(namespaces), agent)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			t, err := scanTrigger(rows)
			if err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, wrapTrigger("listing triggers", err)
	}
	return out, nil
}

// GetTrigger returns one trigger of the call's scope, or ErrTriggerNotFound.
// The webhook endpoint, which has no tenant yet, calls it with the platform
// scope: the unguessable id is the lookup key, and everything after it runs as
// the tenant the row names.
func (s *Store) GetTrigger(ctx context.Context, id string) (Trigger, error) {
	var t Trigger
	err := s.scoped(ctx, func(tx dbtx, scope string) error {
		var err error
		t, err = scanTrigger(tx.QueryRowContext(ctx,
			`SELECT `+triggerCols+` FROM triggers t WHERE t.id = $1 AND ($2::text = '*' OR t.tenant_id = $2)`, id, scope))
		return triggerNotFound(err)
	})
	if err != nil {
		return Trigger{}, wrapTrigger("reading the trigger", err)
	}
	return t, nil
}

// SetTriggerEnabled switches a trigger on or off and returns it.
func (s *Store) SetTriggerEnabled(ctx context.Context, id string, enabled bool) (Trigger, error) {
	var t Trigger
	err := s.scoped(ctx, func(tx dbtx, scope string) error {
		var err error
		t, err = scanTrigger(tx.QueryRowContext(ctx,
			`UPDATE triggers t SET enabled = $3 WHERE t.id = $1 AND ($2::text = '*' OR t.tenant_id = $2) RETURNING `+triggerCols,
			id, scope, enabled))
		return triggerNotFound(err)
	})
	if err != nil {
		return Trigger{}, wrapTrigger("updating the trigger", err)
	}
	return t, nil
}

// DeleteTrigger removes a trigger and returns it.
func (s *Store) DeleteTrigger(ctx context.Context, id string) (Trigger, error) {
	var t Trigger
	err := s.scoped(ctx, func(tx dbtx, scope string) error {
		var err error
		t, err = scanTrigger(tx.QueryRowContext(ctx,
			`DELETE FROM triggers t WHERE t.id = $1 AND ($2::text = '*' OR t.tenant_id = $2) RETURNING `+triggerCols, id, scope))
		return triggerNotFound(err)
	})
	if err != nil {
		return Trigger{}, wrapTrigger("deleting the trigger", err)
	}
	return t, nil
}

// RecordTriggerFire stamps the time of a run a trigger started.
func (s *Store) RecordTriggerFire(ctx context.Context, id string, at time.Time) error {
	return wrapTrigger("recording the trigger fire", s.scoped(ctx, func(tx dbtx, scope string) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE triggers SET last_fired_at = $3, fire_count = fire_count + 1 WHERE id = $1 AND ($2::text = '*' OR tenant_id = $2)`,
			id, scope, at)
		return err
	}))
}

// RecordTriggerRefusal counts a request that failed authentication and keeps the
// reason, so the setup screen can say what the sender got wrong.
func (s *Store) RecordTriggerRefusal(ctx context.Context, id, reason string, at time.Time) error {
	if len(reason) > 200 {
		reason = reason[:200]
	}
	return wrapTrigger("recording the trigger refusal", s.scoped(ctx, func(tx dbtx, scope string) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE triggers SET refused_count = refused_count + 1, last_auth_error = $3, last_auth_error_at = $4
			 WHERE id = $1 AND ($2::text = '*' OR tenant_id = $2)`,
			id, scope, reason, at)
		return err
	}))
}

// ClaimTriggerDelivery remembers deliveryID for the trigger. It returns claimed=true
// when this is the first time the id is seen; otherwise existing is the workflow the
// first delivery started. Ids are forgotten after DeliveryRetention.
func (s *Store) ClaimTriggerDelivery(ctx context.Context, triggerID, tenantID, deliveryID, workflowName string, now time.Time) (existing string, claimed bool, err error) {
	err = s.scoped(ctx, func(tx dbtx, scope string) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM trigger_deliveries WHERE created_at < $1`, now.Add(-DeliveryRetention)); err != nil {
			return err
		}
		var name string
		err := tx.QueryRowContext(ctx, `
			INSERT INTO trigger_deliveries (trigger_id, tenant_id, delivery_id, workflow_name, created_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (trigger_id, delivery_id) DO NOTHING
			RETURNING workflow_name`, triggerID, tenantID, deliveryID, workflowName, now).Scan(&name)
		switch {
		case err == nil:
			claimed = true
			return nil
		case errors.Is(err, sql.ErrNoRows):
			return tx.QueryRowContext(ctx,
				`SELECT workflow_name FROM trigger_deliveries WHERE trigger_id = $1 AND delivery_id = $2`,
				triggerID, deliveryID).Scan(&existing)
		}
		return err
	})
	return existing, claimed, wrapTrigger("claiming the delivery", err)
}

// ReleaseTriggerDelivery forgets a delivery whose workflow could not be created, so the
// sender's retry is accepted.
func (s *Store) ReleaseTriggerDelivery(ctx context.Context, triggerID, deliveryID string) error {
	return wrapTrigger("releasing the delivery", s.scoped(ctx, func(tx dbtx, _ string) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM trigger_deliveries WHERE trigger_id = $1 AND delivery_id = $2`, triggerID, deliveryID)
		return err
	}))
}
