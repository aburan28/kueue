/*
Copyright The Kubernetes Authors.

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

package multikueue

import (
	"context"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	config "sigs.k8s.io/kueue/apis/config/v1beta2"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	workloadjob "sigs.k8s.io/kueue/pkg/controller/jobs/job"
	"sigs.k8s.io/kueue/pkg/features"
	utiltesting "sigs.k8s.io/kueue/pkg/util/testing"
	utiltestingapi "sigs.k8s.io/kueue/pkg/util/testing/v1beta2"
	testingjob "sigs.k8s.io/kueue/pkg/util/testingjobs/job"
	"sigs.k8s.io/kueue/test/util/behavioral"
	"sigs.k8s.io/kueue/test/util/behavioral/integration"
)

var _ = ginkgo.Describe("MultiKueue cluster selector", ginkgo.Label("area:multikueue", "feature:multikueue"), ginkgo.Ordered, ginkgo.ContinueOnFailure, func() {
	const selectorLabel = "accelerator"

	var f *multiKueueFixture

	ginkgo.BeforeAll(func() {
		features.SetFeatureGateDuringTest(ginkgo.GinkgoTB(), features.MultiKueueClusterSelector, true)
		managerTestCluster.fwk.StartManagerForSpec(managerTestCluster.ctx, managerTestCluster.cfg, func(ctx context.Context, mgr manager.Manager) {
			managerAndMultiKueueSetup(ctx, mgr, 2*time.Second, defaultEnabledIntegrations, config.MultiKueueDispatcherModeAllAtOnce)
		})
	})

	ginkgo.BeforeEach(func() {
		f = setupMultiKueueFixture()
	})

	ginkgo.AfterEach(func() {
		f.teardown()
	})

	expectAdmissionCheckCondition := func(ac *kueue.AdmissionCheck, want metav1.Condition) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			updatedAc := &kueue.AdmissionCheck{}
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(ac), updatedAc)).To(gomega.Succeed())
			g.Expect(updatedAc.Status.Conditions).To(gomega.ContainElement(gomega.BeComparableTo(want, behavioral.IgnoreConditionTimestampsAndObservedGeneration)))
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	setClusterLabel := func(cluster *kueue.MultiKueueCluster, value string) {
		ginkgo.GinkgoHelper()
		gomega.Eventually(func(g gomega.Gomega) {
			updated := &kueue.MultiKueueCluster{}
			g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, client.ObjectKeyFromObject(cluster), updated)).To(gomega.Succeed())
			if updated.Labels == nil {
				updated.Labels = map[string]string{}
			}
			if value == "" {
				delete(updated.Labels, selectorLabel)
			} else {
				updated.Labels[selectorLabel] = value
			}
			g.Expect(managerTestCluster.client.Update(managerTestCluster.ctx, updated)).To(gomega.Succeed())
		}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
	}

	ginkgo.It("Should activate the AdmissionCheck from the clusters matching the selector and dispatch to them", func() {
		selectorConfig := utiltestingapi.MakeMultiKueueConfig("selector-config").
			ClusterSelector(map[string]string{selectorLabel: "gpu"}).
			Obj()
		selectorAC := utiltestingapi.MakeAdmissionCheck("selector-ac").
			ControllerName(kueue.MultiKueueControllerName).
			Parameters(kueue.SchemeGroupVersion.Group, "MultiKueueConfig", selectorConfig.Name).
			Obj()
		selectorCq := utiltestingapi.MakeClusterQueue("selector-cq").
			ResourceGroup(*utiltestingapi.MakeFlavorQuotas(string(multikueueTestFlavor)).Resource(corev1.ResourceCPU, "5").Obj()).
			AdmissionChecks(kueue.AdmissionCheckReference(selectorAC.Name)).
			Obj()
		selectorLq := utiltestingapi.MakeLocalQueue("selector-lq", f.managerNs.Name).ClusterQueue(selectorCq.Name).Obj()

		ginkgo.By("creating a MultiKueueConfig with a selector no cluster matches, the AdmissionCheck is inactive", func() {
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, selectorConfig)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, selectorConfig, true)
			})
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, selectorAC)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, selectorAC, true)
			})
			expectAdmissionCheckCondition(selectorAC, metav1.Condition{
				Type:    kueue.AdmissionCheckActive,
				Status:  metav1.ConditionFalse,
				Reason:  "NoUsableClusters",
				Message: "The MultiKueueConfig selects no MultiKueueCluster",
			})
		})

		ginkgo.By("labeling worker1, the AdmissionCheck becomes active", func() {
			setClusterLabel(f.workerCluster1, "gpu")
			expectAdmissionCheckCondition(selectorAC, metav1.Condition{
				Type:    kueue.AdmissionCheckActive,
				Status:  metav1.ConditionTrue,
				Reason:  "Active",
				Message: "The admission check is active",
			})
		})

		ginkgo.By("creating the ClusterQueue and LocalQueue using the AdmissionCheck", func() {
			behavioral.CreateClusterQueuesAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, selectorCq)
			ginkgo.DeferCleanup(func() {
				behavioral.ExpectObjectToBeDeleted(managerTestCluster.ctx, managerTestCluster.client, selectorCq, true)
			})
			behavioral.CreateLocalQueuesAndWaitForActive(managerTestCluster.ctx, managerTestCluster.client, selectorLq)
			// The worker LocalQueues of the fixture are named after the manager ClusterQueue, so
			// the dispatched job needs a LocalQueue with the manager name in the workers.
			worker1Lq := utiltestingapi.MakeLocalQueue(selectorLq.Name, f.worker1Ns.Name).ClusterQueue(f.worker1Cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(worker1TestCluster.ctx, worker1TestCluster.client, worker1Lq)
			worker2Lq := utiltestingapi.MakeLocalQueue(selectorLq.Name, f.worker2Ns.Name).ClusterQueue(f.worker2Cq.Name).Obj()
			behavioral.CreateLocalQueuesAndWaitForActive(worker2TestCluster.ctx, worker2TestCluster.client, worker2Lq)
		})

		job := testingjob.MakeJob("selector-job", f.managerNs.Name).
			ManagedBy(kueue.MultiKueueControllerName).
			Queue(kueue.LocalQueueName(selectorLq.Name)).
			Obj()
		wlLookupKey := types.NamespacedName{Namespace: f.managerNs.Name}

		ginkgo.By("creating a job, it is dispatched to worker1 only", func() {
			behavioral.MustCreate(managerTestCluster.ctx, managerTestCluster.client, job)
			wlLookupKey.Name = workloadjob.GetWorkloadNameForJob(job.Name, job.UID)
			admission := utiltestingapi.MakeAdmission(kueue.ClusterQueueReference(selectorCq.Name)).
				PodSets(utiltestingapi.MakePodSetAssignment(kueue.DefaultPodSetName).Flavor(corev1.ResourceCPU, multikueueTestFlavor).Obj()).
				Obj()
			integration.SetQuotaReservation(managerTestCluster.ctx, managerTestCluster.client, wlLookupKey, admission)

			gomega.Eventually(func(g gomega.Gomega) {
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
				g.Expect(managerWl.Status.NominatedClusterNames).To(gomega.ConsistOf(f.workerCluster1.Name))
				g.Expect(worker1TestCluster.client.Get(worker1TestCluster.ctx, wlLookupKey, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			gomega.Consistently(func(g gomega.Gomega) {
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, wlLookupKey, &kueue.Workload{})).To(utiltesting.BeNotFoundError())
			}, behavioral.ConsistentDuration, behavioral.ShortInterval).Should(gomega.Succeed())
		})

		ginkgo.By("labeling worker2, the pending workload is dispatched to it as well", func() {
			setClusterLabel(f.workerCluster2, "gpu")
			gomega.Eventually(func(g gomega.Gomega) {
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
				g.Expect(managerWl.Status.NominatedClusterNames).To(gomega.ConsistOf(f.workerCluster1.Name, f.workerCluster2.Name))
				g.Expect(worker2TestCluster.client.Get(worker2TestCluster.ctx, wlLookupKey, &kueue.Workload{})).To(gomega.Succeed())
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
		})

		ginkgo.By("removing the label of worker1, the AdmissionCheck stays active and worker1 is no longer nominated", func() {
			setClusterLabel(f.workerCluster1, "")
			gomega.Eventually(func(g gomega.Gomega) {
				managerWl := &kueue.Workload{}
				g.Expect(managerTestCluster.client.Get(managerTestCluster.ctx, wlLookupKey, managerWl)).To(gomega.Succeed())
				g.Expect(managerWl.Status.NominatedClusterNames).To(gomega.ConsistOf(f.workerCluster2.Name))
			}, behavioral.Timeout, behavioral.Interval).Should(gomega.Succeed())
			expectAdmissionCheckCondition(selectorAC, metav1.Condition{
				Type:    kueue.AdmissionCheckActive,
				Status:  metav1.ConditionTrue,
				Reason:  "Active",
				Message: "The admission check is active",
			})
		})
	})

	ginkgo.It("Should reject a MultiKueueConfig with neither clusters nor clusterSelector", func() {
		cfg := utiltestingapi.MakeMultiKueueConfig("empty-config").Obj()
		err := managerTestCluster.client.Create(managerTestCluster.ctx, cfg)
		gomega.Expect(err).To(gomega.HaveOccurred())
		gomega.Expect(err.Error()).To(gomega.ContainSubstring("at least one of the fields in [clusters clusterSelector] must be set"))
	})
})
