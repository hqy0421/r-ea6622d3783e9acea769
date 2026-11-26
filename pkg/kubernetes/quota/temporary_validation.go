package quota

import (
	"fmt"
	"strings"

	quotav1alpha1 "github.com/powerhome/pac-quota-controller/api/v1alpha1"
)

// ValidateTemporaryQuotas enforces the rules the CRD's CEL cannot express on
// its own, chiefly that a temporary increment may only target a resource the
// CRQ already tracks in spec.hard. CEL on the field covers the single-entry
// invariants (expireTime > startTime, amount > 0); this mirrors them with
// clearer messages and adds the cross-field check, so it is safe to call from
// the validating webhook on both CREATE and UPDATE.
func ValidateTemporaryQuotas(crq *quotav1alpha1.ClusterResourceQuota) error {
	for i, tq := range crq.Spec.TemporaryQuotas {
		if tq.Resource == "" {
			return fmt.Errorf("spec.temporaryQuotas[%d]: resource is required", i)
		}
		if _, ok := crq.Spec.Hard[tq.Resource]; !ok {
			return fmt.Errorf(
				"spec.temporaryQuotas[%d]: resource %q must be present in spec.hard; "+
					"a temporary quota can only extend an existing base limit",
				i, tq.Resource)
		}
		if tq.Amount.Sign() <= 0 {
			return fmt.Errorf("spec.temporaryQuotas[%d]: amount for %q must be greater than zero, got %s",
				i, tq.Resource, tq.Amount.String())
		}
		if !tq.ExpireTime.After(tq.StartTime.Time) {
			return fmt.Errorf("spec.temporaryQuotas[%d]: expireTime (%s) must be strictly after startTime (%s) for %q",
				i, tq.ExpireTime.Format(timeFormat), tq.StartTime.Format(timeFormat), tq.Resource)
		}
	}
	return nil
}

// timeFormat is RFC3339 without importing time solely for a layout string;
// metav1.Time renders RFC3339 anyway, but an explicit layout keeps messages
// stable if the zero value ever reaches this path.
const timeFormat = "2006-01-02T15:04:05Z07:00"

// DescribeTemporaryQuotas renders one human-readable line per entry for
// events and logs. Keeping the format in one place guarantees the reconcile
// event and admission logs describe windows identically.
func DescribeTemporaryQuotas(entries []quotav1alpha1.TemporaryQuota) string {
	if len(entries) == 0 {
		return ""
	}
	parts := make([]string, 0, len(entries))
	for _, tq := range entries {
		parts = append(parts, fmt.Sprintf("%s +%s [%s..%s)",
			tq.Resource, tq.Amount.String(),
			tq.StartTime.Format(timeFormat), tq.ExpireTime.Format(timeFormat)))
	}
	return strings.Join(parts, "; ")
}
