package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	quotav1alpha1 "github.com/powerhome/pac-quota-controller/api/v1alpha1"
	"github.com/powerhome/pac-quota-controller/pkg/events"
)

var _ = Describe("Temporary quota reconciliation", func() {
	var (
		logger *zap.Logger
		rec    *fakeEventRecorder
		ctx    context.Context
		req    ctrl.Request
	)

	BeforeEach(func() {
		logger = zap.NewNop()
		rec = &fakeEventRecorder{}
		ctx = context.Background()
		req = ctrl.Request{NamespacedName: client.ObjectKey{Name: "burst-quota"}}
	})

	newReconciler := func(c client.Client) *ClusterResourceQuotaReconciler {
		return &ClusterResourceQuotaReconciler{
			Client:                    c,
			logger:                    logger,
			EventRecorder:             events.NewEventRecorder(rec, logger),
			previousNamespacesByQuota: make(map[string][]string),
			lastQuotaExceededAt:       make(map[string]time.Time),
		}
	}

	nsWithLabels := func(name string, lbls map[string]string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: lbls}}
	}

	// podsQString reads the pods quantity out of a ResourceList without taking
	// the address of a map index (Quantity's String has a pointer receiver).
	podsQString := func(rl quotav1alpha1.ResourceList) string {
		q := rl[corev1.ResourcePods]
		return q.String()
	}

	It("reports the effective limit in status and requeues at the next transition", func() {
		now := time.Now()
		crq := &quotav1alpha1.ClusterResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "burst-quota"},
			Spec: quotav1alpha1.ClusterResourceQuotaSpec{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "burst"}},
				Hard:              quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("10")},
				TemporaryQuotas: []quotav1alpha1.TemporaryQuota{{
					Resource:   corev1.ResourcePods,
					Amount:     resource.MustParse("5"),
					StartTime:  metav1.NewTime(now.Add(-time.Hour)),
					ExpireTime: metav1.NewTime(now.Add(time.Hour)),
				}},
			},
		}
		c := fake.NewClientBuilder().
			WithObjects(crq, nsWithLabels("ns-burst", map[string]string{"team": "burst"})).
			WithStatusSubresource(&quotav1alpha1.ClusterResourceQuota{}).
			Build()

		result, err := newReconciler(c).Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		// The wake must land at (approximately) the expire boundary, with the
		// one-second safety margin applied.
		Expect(result.RequeueAfter).To(BeNumerically(">", time.Hour-time.Second))
		Expect(result.RequeueAfter).To(BeNumerically("<=", time.Hour+requeueSafetyMargin+time.Second))

		updated := &quotav1alpha1.ClusterResourceQuota{}
		Expect(c.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(podsQString(updated.Status.Total.Hard)).To(Equal("15"))
		Expect(podsQString(updated.Status.Total.Temporary)).To(Equal("5"))
	})

	It("reverts status to the base limit after expiry and keeps measured usage", func() {
		now := time.Now()
		// Twelve pods already measured against the earlier raised limit.
		crq := &quotav1alpha1.ClusterResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "burst-quota"},
			Spec: quotav1alpha1.ClusterResourceQuotaSpec{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "burst"}},
				Hard:              quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("10")},
				TemporaryQuotas: []quotav1alpha1.TemporaryQuota{{
					Resource:   corev1.ResourcePods,
					Amount:     resource.MustParse("5"),
					StartTime:  metav1.NewTime(now.Add(-3 * time.Hour)),
					ExpireTime: metav1.NewTime(now.Add(-time.Hour)),
				}},
			},
			Status: quotav1alpha1.ClusterResourceQuotaStatus{
				Total: quotav1alpha1.ResourceQuotaStatus{
					Hard:      quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("15")},
					Temporary: quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("5")},
					Used:      quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("12")},
				},
			},
		}
		// Seed twelve real pods so aggregation keeps reporting 12 rather than zeroing usage.
		objs := []client.Object{crq, nsWithLabels("ns-burst", map[string]string{"team": "burst"})}
		for i := 0; i < 12; i++ {
			objs = append(objs, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
					Namespace: "ns-burst",
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "img"}}},
			})
		}
		c := fake.NewClientBuilder().
			WithObjects(objs...).
			WithStatusSubresource(&quotav1alpha1.ClusterResourceQuota{}).
			Build()

		result, err := newReconciler(c).Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		// Nothing left to wake for once the only entry has lapsed.
		Expect(result.RequeueAfter).To(BeZero())

		updated := &quotav1alpha1.ClusterResourceQuota{}
		Expect(c.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(podsQString(updated.Status.Total.Hard)).To(Equal("10"))
		Expect(updated.Status.Total.Temporary).To(BeEmpty())
		Expect(podsQString(updated.Status.Total.Used)).To(Equal("12"))

		// Usage above the restored base limit must still raise QuotaExceeded.
		Eventually(func() []string { return rec.events }).Should(ContainElement("Warning/QuotaExceeded"))
	})

	It("does not requeue when no temporary quota is configured", func() {
		crq := &quotav1alpha1.ClusterResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "burst-quota"},
			Spec: quotav1alpha1.ClusterResourceQuotaSpec{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "burst"}},
				Hard:              quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("10")},
			},
		}
		c := fake.NewClientBuilder().
			WithObjects(crq, nsWithLabels("ns-burst", map[string]string{"team": "burst"})).
			WithStatusSubresource(&quotav1alpha1.ClusterResourceQuota{}).
			Build()

		result, err := newReconciler(c).Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		updated := &quotav1alpha1.ClusterResourceQuota{}
		Expect(c.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(updated.Status.Total.Temporary).To(BeEmpty())
		Expect(podsQString(updated.Status.Total.Hard)).To(Equal("10"))
	})
})
