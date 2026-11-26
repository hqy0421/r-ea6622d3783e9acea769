package quota

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	quotav1alpha1 "github.com/powerhome/pac-quota-controller/api/v1alpha1"
)

func mkTime(t time.Time) metav1.Time { return metav1.Time{Time: t} }

func testCRQWithTemporary() *quotav1alpha1.ClusterResourceQuota {
	return &quotav1alpha1.ClusterResourceQuota{
		Spec: quotav1alpha1.ClusterResourceQuotaSpec{
			Hard: quotav1alpha1.ResourceList{
				corev1.ResourcePods: resource.MustParse("10"),
				corev1.ResourceCPU:  resource.MustParse("2"),
			},
		},
	}
}

func TestIsActiveWindowBoundaries(t *testing.T) {
	start := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	expire := start.Add(time.Hour)
	entry := quotav1alpha1.TemporaryQuota{StartTime: mkTime(start), ExpireTime: mkTime(expire)}

	cases := []struct {
		name string
		now  time.Time
		want bool
	}{
		{"before start", start.Add(-time.Second), false},
		{"at start is active", start, true},
		{"inside window", start.Add(30 * time.Minute), true},
		{"at expire is already lapsed", expire, false},
		{"after expire", expire.Add(time.Second), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsActive(entry, tc.now); got != tc.want {
				t.Fatalf("IsActive at %s = %v, want %v", tc.now, got, tc.want)
			}
		})
	}
}

func TestResolveTemporaryQuotasEffectiveHard(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	crq := testCRQWithTemporary()
	crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{
		{
			Resource:   corev1.ResourcePods,
			Amount:     resource.MustParse("5"),
			StartTime:  mkTime(now.Add(-time.Hour)),
			ExpireTime: mkTime(now.Add(time.Hour)),
		},
		{
			// A second active entry for the same resource must be summed.
			Resource:   corev1.ResourcePods,
			Amount:     resource.MustParse("2"),
			StartTime:  mkTime(now.Add(-30 * time.Minute)),
			ExpireTime: mkTime(now.Add(2 * time.Hour)),
		},
		{
			// Future entry: not enforced yet but drives the next transition.
			Resource:   corev1.ResourceCPU,
			Amount:     resource.MustParse("1"),
			StartTime:  mkTime(now.Add(30 * time.Minute)),
			ExpireTime: mkTime(now.Add(90 * time.Minute)),
		},
	}

	snapshot := ResolveTemporaryQuotas(crq, now)

	podsHard, ok := snapshot.EffectiveHard(corev1.ResourcePods)
	if !ok {
		t.Fatal("expected pods to be tracked")
	}
	if got := podsHard.String(); got != "17" {
		t.Fatalf("effective pods hard = %s, want 17 (10 base + 5 + 2)", got)
	}
	podsTemp := snapshot.Effective[corev1.ResourcePods].Temporary
	if got := podsTemp.String(); got != "7" {
		t.Fatalf("temporary pods contribution = %s, want 7", got)
	}

	cpuHard, ok := snapshot.EffectiveHard(corev1.ResourceCPU)
	if !ok {
		t.Fatal("expected cpu to be tracked")
	}
	if got := cpuHard.String(); got != "2" {
		t.Fatalf("future entry must not change cpu hard yet, got %s, want 2", got)
	}
	cpuTemp := snapshot.Effective[corev1.ResourceCPU].Temporary
	if got := cpuTemp.Sign(); got != 0 {
		t.Fatalf("future entry must report zero temporary contribution, got sign %d", got)
	}

	if got := snapshot.NextTransition; !got.Equal(now.Add(30 * time.Minute)) {
		t.Fatalf("next transition = %s, want %s (cpu startTime)", got, now.Add(30*time.Minute))
	}
	if got := snapshot.RequeueAfter(now); got != 30*time.Minute {
		t.Fatalf("requeue after = %s, want 30m0s", got)
	}
}

func TestResolveTemporaryQuotasExpiryRestoresBase(t *testing.T) {
	start := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	expire := start.Add(time.Hour)
	crq := testCRQWithTemporary()
	crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
		Resource:   corev1.ResourcePods,
		Amount:     resource.MustParse("5"),
		StartTime:  mkTime(start),
		ExpireTime: mkTime(expire),
	}}

	// During the window the limit is 15...
	active := ResolveTemporaryQuotas(crq, start.Add(30*time.Minute))
	hard, _ := active.EffectiveHard(corev1.ResourcePods)
	if hard.String() != "15" {
		t.Fatalf("active hard = %s, want 15", hard.String())
	}
	if active.NextTransition.Equal(expire) == false {
		t.Fatalf("active snapshot should wake at expire %s, got %s", expire, active.NextTransition)
	}

	// ...and after expiry it is back to the base 10 with no requeue pending.
	// The expired entry stays in spec untouched.
	lapsed := ResolveTemporaryQuotas(crq, expire.Add(time.Second))
	hard, _ = lapsed.EffectiveHard(corev1.ResourcePods)
	if hard.String() != "10" {
		t.Fatalf("lapsed hard = %s, want base 10", hard.String())
	}
	lapsedTemp := lapsed.Effective[corev1.ResourcePods].Temporary
	if lapsedTemp.Sign() != 0 {
		t.Fatal("lapsed entry must contribute zero temporary amount")
	}
	if !lapsed.NextTransition.IsZero() {
		t.Fatalf("expired entry must not schedule a wake, got %s", lapsed.NextTransition)
	}
	if len(crq.Spec.TemporaryQuotas) != 1 {
		t.Fatal("resolution must never mutate or remove spec entries")
	}
}

func TestResolveTemporaryQuotasRestartDeterminism(t *testing.T) {
	// The same spec + instant must produce byte-identical limits on every
	// process: there is no in-memory state in the resolution path.
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	crq := testCRQWithTemporary()
	crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
		Resource:   corev1.ResourcePods,
		Amount:     resource.MustParse("3"),
		StartTime:  mkTime(now.Add(-time.Minute)),
		ExpireTime: mkTime(now.Add(time.Minute)),
	}}

	first := ResolveTemporaryQuotas(crq, now)
	second := ResolveTemporaryQuotas(crq, now)

	h1, _ := first.EffectiveHard(corev1.ResourcePods)
	h2, _ := second.EffectiveHard(corev1.ResourcePods)
	if h1.Cmp(h2) != 0 || !first.NextTransition.Equal(second.NextTransition) {
		t.Fatal("repeated resolution at the same instant diverged")
	}
}

func TestResolveTemporaryQuotasUntrackedResource(t *testing.T) {
	now := time.Now()
	crq := testCRQWithTemporary()
	snapshot := ResolveTemporaryQuotas(crq, now)

	if _, ok := snapshot.EffectiveHard(corev1.ResourceServices); ok {
		t.Fatal("resource absent from hard and temporary entries must be untracked")
	}
	if d := snapshot.RequeueAfter(now); d != 0 {
		t.Fatalf("CRQ without any temporary quota must not requeue, got %s", d)
	}
}

// TestResolveTemporaryQuotasExtensionAndRevocation proves the "stale expiry
// reconcile cannot overwrite an updated config" guarantee: every resolution is
// derived from the current spec, so extending or revoking an entry changes the
// outcome immediately, regardless of when an earlier-scheduled wake fires.
func TestResolveTemporaryQuotasExtensionAndRevocation(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	originalExpiry := now.Add(time.Hour)
	crq := testCRQWithTemporary()
	crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
		Resource:   corev1.ResourcePods,
		Amount:     resource.MustParse("5"),
		StartTime:  mkTime(now.Add(-time.Minute)),
		ExpireTime: mkTime(originalExpiry),
	}}

	first := ResolveTemporaryQuotas(crq, now)
	if !first.NextTransition.Equal(originalExpiry) {
		t.Fatalf("initial wake should target original expiry, got %s", first.NextTransition)
	}

	// Extend: push expireTime two hours further out. A reconcile queued for the
	// old expiry, whenever it actually runs, sees the new spec and recomputes.
	crq.Spec.TemporaryQuotas[0].ExpireTime = mkTime(originalExpiry.Add(2 * time.Hour))
	extended := ResolveTemporaryQuotas(crq, now)
	if !extended.NextTransition.Equal(originalExpiry.Add(2 * time.Hour)) {
		t.Fatalf("extended wake should target the new expiry, got %s", extended.NextTransition)
	}
	hard, _ := extended.EffectiveHard(corev1.ResourcePods)
	if hard.String() != "15" {
		t.Fatalf("extended entry must stay active, got hard %s", hard.String())
	}
	// At the old expiry instant the extended entry is still in force.
	atOldExpiry := ResolveTemporaryQuotas(crq, originalExpiry)
	hard, _ = atOldExpiry.EffectiveHard(corev1.ResourcePods)
	if hard.String() != "15" {
		t.Fatalf("old expiry instant must not lapse an extended entry, got hard %s", hard.String())
	}

	// Revoke: move expireTime into the past. The very next resolution drops the
	// increment even if a wake from the previous configuration is still queued.
	crq.Spec.TemporaryQuotas[0].ExpireTime = mkTime(now.Add(-time.Minute))
	revoked := ResolveTemporaryQuotas(crq, now)
	hard, _ = revoked.EffectiveHard(corev1.ResourcePods)
	if hard.String() != "10" {
		t.Fatalf("revoked entry must restore base hard immediately, got %s", hard.String())
	}
	if !revoked.NextTransition.IsZero() {
		t.Fatalf("revoked entry must leave no pending wake, got %s", revoked.NextTransition)
	}
}
