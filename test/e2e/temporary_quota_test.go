package e2e

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	quotav1alpha1 "github.com/powerhome/pac-quota-controller/api/v1alpha1"
	testutils "github.com/powerhome/pac-quota-controller/test/utils"
)

var _ = Describe("CRQ Temporary Quota E2E", func() {
	var suffix, team string

	BeforeEach(func() {
		suffix = testutils.GenerateTestSuffix()
		team = "tq-" + suffix
	})

	// statusPodsHard polls until status.total.hard and status.total.temporary
	// for pods match the expected strings.
	statusPodsHard := func(crqName, wantHard, wantTemporary string) {
		Eventually(func(g Gomega) {
			got := &quotav1alpha1.ClusterResourceQuota{}
			g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: crqName}, got)).To(Succeed())
			hard := got.Status.Total.Hard[corev1.ResourcePods]
			g.Expect(hard.String()).To(Equal(wantHard))
			temp := got.Status.Total.Temporary[corev1.ResourcePods]
			g.Expect(temp.String()).To(Equal(wantTemporary))
		}, Timeout, Interval).Should(Succeed())
	}

	It("enforces the raised limit in-window, then restores the base limit at expiry without deleting usage", func() {
		ns, err := testutils.CreateNamespace(ctx, k8sClient, "tq-ns-"+suffix, map[string]string{"team": team})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })

		now := time.Now()
		// A deliberately short window so the expiry transition happens inside the test.
		expire := now.Add(45 * time.Second)
		crq := &quotav1alpha1.ClusterResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "tq-crq-" + suffix},
			Spec: quotav1alpha1.ClusterResourceQuotaSpec{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": team}},
				Hard:              quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("2")},
				TemporaryQuotas: []quotav1alpha1.TemporaryQuota{{
					Resource:   corev1.ResourcePods,
					Amount:     resource.MustParse("3"),
					StartTime:  metav1.NewTime(now.Add(-time.Minute)),
					ExpireTime: metav1.NewTime(expire),
				}},
			},
		}
		Expect(k8sClient.Create(ctx, crq)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, crq) })

		By("reporting the effective limit in status")
		statusPodsHard(crq.Name, "5", "3")

		By("admitting pods past the base limit but within the raised limit")
		for i := 0; i < 3; i++ {
			pod, perr := testutils.CreatePod(ctx, k8sClient, ns.Name, "tq-pod-"+suffix+"-"+string(rune('a'+i)), nil, nil)
			Expect(perr).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod) })
		}
		Expect(testutils.WaitForCRQResourceUsage(
			ctx, k8sClient, crq.Name, corev1.ResourcePods, resource.MustParse("3"),
		)).To(Succeed())

		By("reverting to the base limit after expiry while measured usage stays")
		statusPodsHard(crq.Name, "2", "0")
		Expect(testutils.WaitForCRQResourceUsage(
			ctx, k8sClient, crq.Name, corev1.ResourcePods, resource.MustParse("3"),
		)).To(Succeed())

		By("denying new requests against the restored base limit")
		denyErr := testutils.EventuallyDenied(ctx, k8sClient, func() (client.Object, error) {
			return testutils.CreatePod(ctx, k8sClient, ns.Name, "tq-over-"+suffix, nil, nil)
		})
		Expect(denyErr).To(HaveOccurred())

		By("recording QuotaExceeded for usage that now exceeds the base limit")
		Eventually(func() []string {
			return crqEventReasons(crq.Name)
		}, Timeout, Interval).Should(ContainElement("QuotaExceeded"))
	})

	It("reacts immediately when an active entry is revoked", func() {
		ns, err := testutils.CreateNamespace(ctx, k8sClient, "tq-rev-ns-"+suffix, map[string]string{"team": team})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, ns) })

		now := time.Now()
		crq, err := testutils.CreateClusterResourceQuota(ctx, k8sClient, "tq-rev-crq-"+suffix,
			&metav1.LabelSelector{MatchLabels: map[string]string{"team": team}},
			quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("2")})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, crq) })

		By("adding an active temporary increment")
		addIncrement := func(c *quotav1alpha1.ClusterResourceQuota) error {
			c.Spec.TemporaryQuotas = []quotav1alpha1.TemporaryQuota{{
				Resource:   corev1.ResourcePods,
				Amount:     resource.MustParse("3"),
				StartTime:  metav1.NewTime(now.Add(-time.Minute)),
				ExpireTime: metav1.NewTime(now.Add(time.Hour)),
			}}
			return nil
		}
		Expect(testutils.UpdateClusterResourceQuotaSpec(
			ctx, k8sClient, crq.Name, addIncrement)).To(Succeed())
		statusPodsHard(crq.Name, "5", "3")

		By("revoking it by moving expireTime into the past")
		revokeIncrement := func(c *quotav1alpha1.ClusterResourceQuota) error {
			c.Spec.TemporaryQuotas[0].ExpireTime = metav1.NewTime(now.Add(-time.Minute))
			return nil
		}
		Expect(testutils.UpdateClusterResourceQuotaSpec(
			ctx, k8sClient, crq.Name, revokeIncrement)).To(Succeed())
		statusPodsHard(crq.Name, "2", "0")

		By("enforcing the base limit again without a controller restart")
		denyErr := testutils.EventuallyDenied(ctx, k8sClient, func() (client.Object, error) {
			return testutils.CreatePod(ctx, k8sClient, ns.Name, "tq-rev-pod-"+suffix, nil, nil)
		})
		Expect(denyErr).To(HaveOccurred())
	})

	It("rejects a temporary entry for a resource that is not in spec.hard", func() {
		now := time.Now()
		crq := &quotav1alpha1.ClusterResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: "tq-invalid-" + suffix},
			Spec: quotav1alpha1.ClusterResourceQuotaSpec{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": team}},
				Hard:              quotav1alpha1.ResourceList{corev1.ResourcePods: resource.MustParse("2")},
				TemporaryQuotas: []quotav1alpha1.TemporaryQuota{{
					Resource:   corev1.ResourceServices,
					Amount:     resource.MustParse("1"),
					StartTime:  metav1.NewTime(now),
					ExpireTime: metav1.NewTime(now.Add(time.Hour)),
				}},
			},
		}
		err := k8sClient.Create(ctx, crq)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be present in spec.hard"))
	})
})
