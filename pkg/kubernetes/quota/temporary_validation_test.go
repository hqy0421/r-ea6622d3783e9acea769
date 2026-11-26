package quota

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	quotav1alpha1 "github.com/powerhome/pac-quota-controller/api/v1alpha1"
)

func TestValidateTemporaryQuotas(t *testing.T) {
	base := func() *quotav1alpha1.ClusterResourceQuota {
		return &quotav1alpha1.ClusterResourceQuota{
			Spec: quotav1alpha1.ClusterResourceQuotaSpec{
				Hard: quotav1alpha1.ResourceList{
					corev1.ResourcePods: resource.MustParse("10"),
				},
			},
		}
	}
	now := time.Now()

	t.Run("accepts a valid entry", func(t *testing.T) {
		crq := base()
		crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
			Resource:   corev1.ResourcePods,
			Amount:     resource.MustParse("5"),
			StartTime:  metav1.NewTime(now),
			ExpireTime: metav1.NewTime(now.Add(time.Hour)),
		}}
		if err := ValidateTemporaryQuotas(crq); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects resource missing from hard", func(t *testing.T) {
		crq := base()
		crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
			Resource:   corev1.ResourceServices,
			Amount:     resource.MustParse("1"),
			StartTime:  metav1.NewTime(now),
			ExpireTime: metav1.NewTime(now.Add(time.Hour)),
		}}
		err := ValidateTemporaryQuotas(crq)
		if err == nil || !strings.Contains(err.Error(), "must be present in spec.hard") {
			t.Fatalf("expected spec.hard membership error, got %v", err)
		}
	})

	t.Run("rejects empty resource", func(t *testing.T) {
		crq := base()
		crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
			Resource:   "",
			Amount:     resource.MustParse("1"),
			StartTime:  metav1.NewTime(now),
			ExpireTime: metav1.NewTime(now.Add(time.Hour)),
		}}
		if err := ValidateTemporaryQuotas(crq); err == nil {
			t.Fatal("expected error for empty resource")
		}
	})

	t.Run("rejects zero and negative amounts", func(t *testing.T) {
		for _, amount := range []string{"0", "-1"} {
			crq := base()
			crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
				Resource:   corev1.ResourcePods,
				Amount:     resource.MustParse(amount),
				StartTime:  metav1.NewTime(now),
				ExpireTime: metav1.NewTime(now.Add(time.Hour)),
			}}
			err := ValidateTemporaryQuotas(crq)
			if err == nil || !strings.Contains(err.Error(), "must be greater than zero") {
				t.Fatalf("amount %s: expected positive-amount error, got %v", amount, err)
			}
		}
	})

	t.Run("rejects expireTime not after startTime", func(t *testing.T) {
		crq := base()
		at := metav1.NewTime(now)
		crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
			Resource:   corev1.ResourcePods,
			Amount:     resource.MustParse("1"),
			StartTime:  at,
			ExpireTime: at,
		}}
		err := ValidateTemporaryQuotas(crq)
		if err == nil || !strings.Contains(err.Error(), "must be strictly after startTime") {
			t.Fatalf("expected window error, got %v", err)
		}
	})

	t.Run("accepts multiple entries and empty list", func(t *testing.T) {
		crq := base()
		crq.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{
			{
				Resource:   corev1.ResourcePods,
				Amount:     resource.MustParse("1"),
				StartTime:  metav1.NewTime(now),
				ExpireTime: metav1.NewTime(now.Add(time.Hour)),
			},
			{
				Resource:   corev1.ResourcePods,
				Amount:     resource.MustParse("2"),
				StartTime:  metav1.NewTime(now.Add(2 * time.Hour)),
				ExpireTime: metav1.NewTime(now.Add(3 * time.Hour)),
			},
		}
		if err := ValidateTemporaryQuotas(crq); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := ValidateTemporaryQuotas(base()); err != nil {
			t.Fatalf("empty list should be valid: %v", err)
		}
	})
}

func TestDescribeTemporaryQuotas(t *testing.T) {
	if got := DescribeTemporaryQuotas(nil); got != "" {
		t.Fatalf("nil entries should render empty, got %q", got)
	}
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	entries := []quotav1alpha1.TemporaryQuota{{
		Resource:   corev1.ResourcePods,
		Amount:     resource.MustParse("5"),
		StartTime:  metav1.NewTime(now),
		ExpireTime: metav1.NewTime(now.Add(time.Hour)),
	}}
	got := DescribeTemporaryQuotas(entries)
	if !strings.Contains(got, "pods") || !strings.Contains(got, "+5") {
		t.Fatalf("description missing key fields: %q", got)
	}
}
