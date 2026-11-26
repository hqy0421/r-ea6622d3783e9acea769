package v1alpha1

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	quotav1alpha1 "github.com/powerhome/pac-quota-controller/api/v1alpha1"
	pkglogger "github.com/powerhome/pac-quota-controller/pkg/logger"
)

var _ = Describe("Temporary quota admission behavior", func() {
	logger := zap.NewNop()
	now := time.Now()

	// makeTemporaryCRQ builds a CRQ whose base pods limit is 10, with optional
	// temporary entries and a seeded observed usage.
	makeTemporaryCRQ := func(used string, entries ...quotav1alpha1.TemporaryQuota) *quotav1alpha1.ClusterResourceQuota {
		crq := makeCRQ("burst-crq", nil,
			quotav1alpha1.ResourceList{corev1.ResourcePods: quantity("10")},
			quotav1alpha1.ResourceList{corev1.ResourcePods: quantity(used)},
		)
		crq.Spec.TemporaryQuotas = entries
		return crq
	}

	It("admits under the raised effective limit while the increment is active", func() {
		crq := makeTemporaryCRQ("10", quotav1alpha1.TemporaryQuota{
			Resource:   corev1.ResourcePods,
			Amount:     quantity("5"),
			StartTime:  metav1.NewTime(now.Add(-time.Hour)),
			ExpireTime: metav1.NewTime(now.Add(time.Hour)),
		})

		// Base limit would deny at 10 + 1; the active +5 makes 11 <= 15.
		Expect(validateCRQStatusUsage(crq, corev1.ResourcePods, quantity("1"), logger, "")).
			To(Succeed())
	})

	It("denies once the request would cross the raised limit", func() {
		crq := makeTemporaryCRQ("14", quotav1alpha1.TemporaryQuota{
			Resource:   corev1.ResourcePods,
			Amount:     quantity("5"),
			StartTime:  metav1.NewTime(now.Add(-time.Hour)),
			ExpireTime: metav1.NewTime(now.Add(time.Hour)),
		})

		err := validateCRQStatusUsage(crq, corev1.ResourcePods, quantity("2"), logger, "")
		Expect(err).To(HaveOccurred())
		// The denial message must quote the effective limit (15), not the base (10).
		Expect(err.Error()).To(ContainSubstring("quota limit 15"))
	})

	It("judges new requests against the base limit again after expiry while keeping measured usage", func() {
		// 12 pods already exist: above the base 10 but within the earlier 15.
		// The increment has lapsed, so any new request must be denied even
		// though status still reports the full measured usage.
		crq := makeTemporaryCRQ("12", quotav1alpha1.TemporaryQuota{
			Resource:   corev1.ResourcePods,
			Amount:     quantity("5"),
			StartTime:  metav1.NewTime(now.Add(-2 * time.Hour)),
			ExpireTime: metav1.NewTime(now.Add(-time.Hour)),
		})

		err := validateCRQStatusUsage(crq, corev1.ResourcePods, quantity("1"), logger, "")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("quota limit 10"))
		Expect(err.Error()).To(ContainSubstring("current usage 12"))
	})

	It("ignores a not-yet-started increment", func() {
		crq := makeTemporaryCRQ("10", quotav1alpha1.TemporaryQuota{
			Resource:   corev1.ResourcePods,
			Amount:     quantity("5"),
			StartTime:  metav1.NewTime(now.Add(time.Hour)),
			ExpireTime: metav1.NewTime(now.Add(2 * time.Hour)),
		})

		err := validateCRQStatusUsage(crq, corev1.ResourcePods, quantity("1"), logger, "")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("quota limit 10"))
	})

	It("sums multiple active increments for the same resource", func() {
		crq := makeTemporaryCRQ("10",
			quotav1alpha1.TemporaryQuota{
				Resource:   corev1.ResourcePods,
				Amount:     quantity("3"),
				StartTime:  metav1.NewTime(now.Add(-time.Hour)),
				ExpireTime: metav1.NewTime(now.Add(time.Hour)),
			},
			quotav1alpha1.TemporaryQuota{
				Resource:   corev1.ResourcePods,
				Amount:     quantity("2"),
				StartTime:  metav1.NewTime(now.Add(-time.Hour)),
				ExpireTime: metav1.NewTime(now.Add(time.Hour)),
			},
		)

		// 10 used + 5 requested = 15 = base 10 + 3 + 2: exactly at the limit.
		Expect(validateCRQStatusUsage(crq, corev1.ResourcePods, quantity("5"), logger, "")).
			To(Succeed())
	})
})

var _ = Describe("ClusterResourceQuotaWebhook temporary quota validation", func() {
	// newValidationWebhook mirrors the production wiring with in-memory clients.
	newValidationWebhook := func() *ClusterResourceQuotaWebhook {
		crqClient := newTestCRQClient()
		return NewClusterResourceQuotaWebhook(fake.NewSimpleClientset(), crqClient, pkglogger.L())
	}

	buildCRQ := func(entry quotav1alpha1.TemporaryQuota) *quotav1alpha1.ClusterResourceQuota {
		return &quotav1alpha1.ClusterResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "tq-crq"},
			Spec: quotav1alpha1.ClusterResourceQuotaSpec{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "x"}},
				Hard:              quotav1alpha1.ResourceList{corev1.ResourcePods: quantity("10")},
				TemporaryQuotas:   []quotav1alpha1.TemporaryQuota{entry},
			},
		}
	}

	It("rejects a temporary entry for a resource absent from spec.hard", func() {
		now := time.Now()
		crq := buildCRQ(quotav1alpha1.TemporaryQuota{
			Resource:   corev1.ResourceServices,
			Amount:     quantity("1"),
			StartTime:  metav1.NewTime(now),
			ExpireTime: metav1.NewTime(now.Add(time.Hour)),
		})

		_, err := newValidationWebhook().validateOperation(context.Background(), crq)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be present in spec.hard"))
	})

	It("rejects a non-positive amount", func() {
		now := time.Now()
		crq := buildCRQ(quotav1alpha1.TemporaryQuota{
			Resource:   corev1.ResourcePods,
			Amount:     quantity("0"),
			StartTime:  metav1.NewTime(now),
			ExpireTime: metav1.NewTime(now.Add(time.Hour)),
		})

		_, err := newValidationWebhook().validateOperation(context.Background(), crq)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be greater than zero"))
	})

	It("rejects an inverted time window", func() {
		now := time.Now()
		crq := buildCRQ(quotav1alpha1.TemporaryQuota{
			Resource:   corev1.ResourcePods,
			Amount:     quantity("1"),
			StartTime:  metav1.NewTime(now.Add(2 * time.Hour)),
			ExpireTime: metav1.NewTime(now),
		})

		_, err := newValidationWebhook().validateOperation(context.Background(), crq)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be strictly after startTime"))
	})

	It("accepts a well-formed temporary quota", func() {
		now := time.Now()
		crq := buildCRQ(quotav1alpha1.TemporaryQuota{
			Resource:   corev1.ResourcePods,
			Amount:     quantity("4"),
			StartTime:  metav1.NewTime(now),
			ExpireTime: metav1.NewTime(now.Add(time.Hour)),
		})

		_, err := newValidationWebhook().validateOperation(context.Background(), crq)
		Expect(err).NotTo(HaveOccurred())
	})
})
