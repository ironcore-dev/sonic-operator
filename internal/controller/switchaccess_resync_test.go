// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

// kubermatic-labs/sonic-operator#127: a resync pass lists the four RBAC
// kinds and the Switches once, and uses that snapshot only to pick the
// switches to reconcile. The reconcile of a picked switch lists again,
// uncached, before it grants or revokes anything, and a change the snapshot
// missed is found by the next pass.
var _ = Describe("Switch access resync pass", func() {
	It("decides nothing from its snapshot: a picked switch is reconciled from fresh lists, and what a pass misses the next one finds", func() {
		const name = "zzs-resync-stale"
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: api.SwitchConfigNamespace}}))).To(Succeed())
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		sw := &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: api.SwitchSpec{
			MacAddress: "AA:BB:CC:00:7B:01", SerialNumber: "SN-" + name, ProvisioningGeneration: 1,
		}}
		Expect(k8sClient.Create(ctx, sw)).To(Succeed())
		sw.Status.EnrolledProvisioningGeneration = 1
		Expect(k8sClient.Status().Update(ctx, sw)).To(Succeed())
		plain := &SwitchAccessReconciler{Client: base, APIReader: base}
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, &api.Switch{ObjectMeta: metav1.ObjectMeta{Name: name}})
			_ = plain.Revoke(ctx, name, "")
		})
		Expect(plain.Grant(ctx, sw)).To(Succeed())
		identity := api.SwitchIdentityUsername(name, sw.UID, 1)

		// A binding of the switch's identity is written right after the pass
		// listed the RoleBindings: the snapshot misses it.
		late := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Namespace: api.SwitchConfigNamespace, Name: name + "-late"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "view"},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: identity}},
		}
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, late) })
		var lists atomic.Int32
		var writeLate atomic.Bool
		counting := &SwitchAccessReconciler{Client: base, APIReader: interceptor.NewClient(base, interceptor.Funcs{
			List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				lists.Add(1)
				if err := cl.List(ctx, list, opts...); err != nil {
					return err
				}
				if _, ok := list.(*rbacv1.RoleBindingList); ok && writeLate.CompareAndSwap(true, false) {
					Expect(k8sClient.Create(ctx, late)).To(Succeed())
				}
				return nil
			},
		})}

		By("the first pass misses the late binding, and changes nothing")
		writeLate.Store(true)
		names, err := counting.resyncCandidates(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(lists.Load()).To(BeEquivalentTo(5), "four RBAC kinds and the Switches, once for the pass")
		Expect(names).NotTo(ContainElement(name))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(late), &rbacv1.RoleBinding{})).To(Succeed())

		By("the next pass finds it")
		lists.Store(0)
		names, err = counting.resyncCandidates(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(lists.Load()).To(BeEquivalentTo(5))
		Expect(names).To(ContainElement(name))

		By("the reconcile of the picked switch lists the four kinds again, uncached, and removes it")
		lists.Store(0)
		_, err = counting.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
		Expect(err).NotTo(HaveOccurred())
		Expect(lists.Load()).To(BeNumerically(">=", 4), "the grant re-lists the four RBAC kinds")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(late), &rbacv1.RoleBinding{})).To(Satisfy(apierrors.IsNotFound))
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: api.SwitchConfigNamespace, Name: SwitchRoleName(identity)}, &rbacv1.RoleBinding{})).To(Succeed())

		lists.Store(0)
		names, err = counting.resyncCandidates(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(lists.Load()).To(BeEquivalentTo(5))
		Expect(names).NotTo(ContainElement(name), "the access is in place again")
	})
})
