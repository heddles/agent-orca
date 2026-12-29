package controller

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	agentorcav1alpha1 "github.com/heddles/agent-orca/api/v1alpha1"
	"github.com/heddles/agent-orca/internal/tenancy"
)

// Values of TenantConfigReconciler.PersonalBackfill.
const (
	personalBackfillApply  = "apply"
	personalBackfillDryRun = "dry-run"
	personalBackfillOff    = "off"
)

var personalTenantBackfilled = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "agentorca_rbac_personal_tenant_backfilled_total",
	Help: "Personal workspaces found open to every user of their IdP, by outcome (applied or dry_run).",
}, []string{"result"})

func init() {
	ctrlmetrics.Registry.MustRegister(personalTenantBackfilled)
}

// closePersonalTenant makes an existing personal workspace members-only. A
// workspace created before they were closed has no spec.roles block, which
// gives every signed-in user of the IdP the default role; it also admits any
// login of its issuer once its last member is gone. The patch adds an
// explicit empty roles block and binds the federated matchClaim to the
// workspace owner (its first member). It only touches workspaces that are
// personal by structure (tenancy.IsPersonal) and have a member, so shared
// tenants, whose unset roles block is meaningful, are never changed.
func (r *TenantConfigReconciler) closePersonalTenant(ctx context.Context, tc *agentorcav1alpha1.TenantConfig) error {
	mode := r.PersonalBackfill
	if mode == "" {
		mode = personalBackfillApply
	}
	if mode == personalBackfillOff || !tenancy.IsPersonal(tc) || len(tc.Spec.Members) == 0 {
		return nil
	}
	needRoles := tc.Spec.Roles == nil
	fed := tc.Spec.Federated
	needClaim := fed != nil && fed.MatchClaim == "" && tc.Spec.Members[0].Subject != ""
	if !needRoles && !needClaim {
		return nil
	}
	if mode == personalBackfillDryRun {
		personalTenantBackfilled.WithLabelValues("dry_run").Inc()
		slog.Info("personal tenant would be closed", "tenant", tc.Name, "roles", needRoles, "matchClaim", needClaim)
		return nil
	}
	patch := client.MergeFrom(tc.DeepCopy())
	if needRoles {
		tc.Spec.Roles = &agentorcav1alpha1.TenantRoles{}
	}
	if needClaim {
		fed.MatchClaim = fed.ClaimMappings.UserID
		if fed.MatchClaim == "" {
			fed.MatchClaim = "sub"
		}
		fed.MatchValue = tc.Spec.Members[0].Subject
	}
	if err := r.Patch(ctx, tc, patch); err != nil {
		return fmt.Errorf("closing personal tenant %q: %w", tc.Name, err)
	}
	personalTenantBackfilled.WithLabelValues("applied").Inc()
	slog.Info("personal tenant closed to its owner", "tenant", tc.Name, "roles", needRoles, "matchClaim", needClaim)
	return nil
}
