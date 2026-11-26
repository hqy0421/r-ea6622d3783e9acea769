package quota

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	quotav1alpha1 "github.com/powerhome/pac-quota-controller/api/v1alpha1"
)

// EffectiveLimit is the outcome of resolving spec.hard against the temporary
// quota entries at one instant: the limit admission must enforce, how much of
// it is temporarily contributed (so status/metrics can expose base vs. burst),
// and when the active set next changes (so reconcile can requeue exactly once
// per transition instead of polling).
type EffectiveLimit struct {
	// Hard is base hard plus every active temporary increment for the resource.
	Hard resource.Quantity
	// Temporary is the sum of active increments only; zero when none are active.
	Temporary resource.Quantity
}

// TemporaryQuotaSnapshot is the time-aware resolution of a CRQ's temporary
// quota list. All fields are computed from spec + clock, never from mutable
// controller state, so a restart at the same instant yields an identical result.
type TemporaryQuotaSnapshot struct {
	// Effective maps every resource named by either spec.hard or an active
	// temporary entry to its currently enforced limit.
	Effective map[corev1.ResourceName]EffectiveLimit
	// NextTransition is the earliest startTime/expireTime of an entry that has
	// not yet taken effect or not yet expired. Zero when no future transition
	// exists (nothing to requeue for).
	NextTransition time.Time
}

// IsActive reports whether a temporary entry is in force at instant now:
// the half-open window [startTime, expireTime). An entry expiring exactly now
// has already lapsed, which is what makes "after expireTime new requests use
// the base limit" true without any cleanup write.
func IsActive(t quotav1alpha1.TemporaryQuota, now time.Time) bool {
	return !now.Before(t.StartTime.Time) && now.Before(t.ExpireTime.Time)
}

// ResolveTemporaryQuotas computes the enforced limits for a CRQ at instant now.
// It is a pure function of (spec, now): the same CRQ object and clock always
// produce the same snapshot, which is the guarantee behind restart-safe expiry
// and reconciliation. Callers outside tests should pass time.Now().
func ResolveTemporaryQuotas(crq *quotav1alpha1.ClusterResourceQuota, now time.Time) TemporaryQuotaSnapshot {
	snapshot := TemporaryQuotaSnapshot{
		Effective: make(map[corev1.ResourceName]EffectiveLimit, len(crq.Spec.Hard)),
	}

	// Seed with the base limits so resources without any temporary entry keep
	// behaving exactly as before this feature existed.
	for name, base := range crq.Spec.Hard {
		snapshot.Effective[name] = EffectiveLimit{Hard: base.DeepCopy()}
	}

	for i := range crq.Spec.TemporaryQuotas {
		entry := crq.Spec.TemporaryQuotas[i]
		switch {
		case now.Before(entry.StartTime.Time):
			snapshot.noteTransition(entry.StartTime.Time, now)
		case IsActive(entry, now):
			limit := snapshot.Effective[entry.Resource]
			limit.Hard.Add(entry.Amount)
			limit.Temporary.Add(entry.Amount)
			snapshot.Effective[entry.Resource] = limit
			snapshot.noteTransition(entry.ExpireTime.Time, now)
		default:
			// Expired entry: it contributes nothing and requires no requeue.
			// It stays in spec untouched, and observed usage is never re-based.
		}
	}

	return snapshot
}

// noteTransition tracks the earliest future flip point. Equal/zero timestamps
// are handled by the zero-value guard in Before alone.
func (s *TemporaryQuotaSnapshot) noteTransition(at, now time.Time) {
	if at.IsZero() || !at.After(now) {
		return
	}
	if s.NextTransition.IsZero() || at.Before(s.NextTransition) {
		s.NextTransition = at
	}
}

// EffectiveHard returns the enforced quantity for one resource and whether the
// CRQ tracks it at all. Resources absent from both hard and the active set are
// untracked (callers admit them, matching the pre-feature behavior).
func (s TemporaryQuotaSnapshot) EffectiveHard(name corev1.ResourceName) (resource.Quantity, bool) {
	limit, ok := s.Effective[name]
	if !ok {
		return resource.Quantity{}, false
	}
	return limit.Hard, true
}

// RequeueAfter returns how long to wait until the next window transition, or
// zero when there is nothing to wake for. The controller adds a small safety
// margin at the call site; this stays a pure subtraction for testability.
func (s TemporaryQuotaSnapshot) RequeueAfter(now time.Time) time.Duration {
	if s.NextTransition.IsZero() {
		return 0
	}
	d := s.NextTransition.Sub(now)
	if d <= 0 {
		return 0
	}
	return d
}
