/*
Copyright 2026 VEXXHOST, Inc.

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

package controllers

import (
	"context"
	"encoding/json"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	helmv1 "sigs.k8s.io/cluster-api-addon-provider-helm/api/v1alpha1"
	addonsv1 "sigs.k8s.io/cluster-api/api/addons/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/kubeconfig"

	cniv1 "github.com/vexxhost/cluster-api-addon-provider-cni/api/v1alpha1"
)

// The workload cluster of every test Cluster is the envtest API server itself.

func newNamespace(ctx context.Context, t *testing.T) string {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "cni-"}}
	NewWithT(t).Expect(envClient.Create(ctx, ns)).To(Succeed())
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), ns) })
	return ns.Name
}

func newCluster(ctx context.Context, t *testing.T, namespace string, labels map[string]string) *clusterv1.Cluster {
	t.Helper()
	g := NewWithT(t)
	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: namespace, Labels: labels},
		Spec: clusterv1.ClusterSpec{
			ClusterNetwork: clusterv1.ClusterNetwork{
				Pods: clusterv1.NetworkRanges{CIDRBlocks: []string{"10.100.0.0/16"}},
			},
			ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: "10.0.0.10", Port: 6443},
		},
	}
	g.Expect(envClient.Create(ctx, cluster)).To(Succeed())
	g.Expect(envClient.Create(ctx, kubeconfig.GenerateSecret(cluster, kubeconfig.FromEnvTestConfig(envConfig, cluster)))).To(Succeed())
	cluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
	cluster.Status.Initialization.ControlPlaneInitialized = ptr.To(true)
	g.Expect(envClient.Status().Update(ctx, cluster)).To(Succeed())
	return cluster
}

func newClusterCNI(ctx context.Context, t *testing.T, cluster *clusterv1.Cluster, spec cniv1.ClusterCNISpec) *cniv1.ClusterCNI {
	t.Helper()
	cni := &cniv1.ClusterCNI{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace},
		Spec:       spec,
	}
	NewWithT(t).Expect(envClient.Create(ctx, cni)).To(Succeed())
	return cni
}

func getHRP(ctx context.Context, g Gomega, cluster *clusterv1.Cluster) *helmv1.HelmReleaseProxy {
	return getNamedHRP(ctx, g, cluster, cluster.Name+"-cni")
}

func getNamedHRP(ctx context.Context, g Gomega, cluster *clusterv1.Cluster, name string) *helmv1.HelmReleaseProxy {
	hrp := &helmv1.HelmReleaseProxy{}
	g.Expect(envClient.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, hrp)).To(Succeed())
	return hrp
}

// markDeployed does what CAAPH does once a release is deployed.
func markDeployed(ctx context.Context, t *testing.T, cluster *clusterv1.Cluster, version string) {
	t.Helper()
	markNamedDeployed(ctx, t, cluster, cluster.Name+"-cni", version)
}

func markNamedDeployed(ctx context.Context, t *testing.T, cluster *clusterv1.Cluster, name, version string) {
	t.Helper()
	g := NewWithT(t)
	g.Eventually(func(g Gomega) {
		hrp := getNamedHRP(ctx, g, cluster, name)
		g.Expect(hrp.Spec.Version).To(Equal(version))
		hrp.Status.ObservedGeneration = hrp.Generation
		hrp.Status.Status = "deployed"
		conditions.Set(hrp, metav1.Condition{Type: clusterv1.ReadyCondition, Status: metav1.ConditionTrue, Reason: "Deployed"})
		g.Expect(envClient.Status().Update(ctx, hrp)).To(Succeed())
	}, eventually...).Should(Succeed())
}

func readyReason(ctx context.Context, g Gomega, cni *cniv1.ClusterCNI) string {
	got := &cniv1.ClusterCNI{}
	g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
	c := meta.FindStatusCondition(got.Status.Conditions, cniv1.ReadyCondition)
	if c == nil {
		return ""
	}
	return c.Reason
}

func TestFreshInstall(t *testing.T) {
	requireEnvtest(t)
	g := NewWithT(t)
	ctx := context.Background()

	cluster := newCluster(ctx, t, newNamespace(ctx, t), nil)
	cni := newClusterCNI(ctx, t, cluster, cniv1.ClusterCNISpec{Type: "calico"})

	// Auto mode picks the newest Calico for the envtest Kubernetes version,
	// whose CRDs come from a separate chart the controller applies first, in a
	// namespace labeled for the operator's Pod Security level.
	var crdVersion string
	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		g.Expect(got.Status.CRDVersion).ToNot(BeEmpty())
		crdVersion = got.Status.CRDVersion
	}, "120s", "500ms").Should(Succeed())
	crd := &apiextensionsv1.CustomResourceDefinition{}
	g.Expect(envClient.Get(ctx, client.ObjectKey{Name: "installations.operator.tigera.io"}, crd)).To(Succeed())
	ns := &corev1.Namespace{}
	g.Expect(envClient.Get(ctx, client.ObjectKey{Name: "tigera-operator"}, ns)).To(Succeed())
	g.Expect(ns.Labels).To(HaveKeyWithValue("pod-security.kubernetes.io/enforce", "privileged"))

	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		g.Expect(hrp.Spec.Version).To(Equal(crdVersion))
		g.Expect(hrp.Spec.ChartName).To(Equal("tigera-operator"))
		g.Expect(hrp.Spec.ReleaseNamespace).To(Equal("tigera-operator"))
		g.Expect(hrp.Spec.Options.TakeOwnership).To(BeTrue())
		g.Expect(hrp.Annotations).ToNot(HaveKey(adoptingAnnotation))
		g.Expect(hrp.OwnerReferences).To(ContainElement(HaveField("Name", cluster.Name)))
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.InstallingReason))
	}, eventually...).Should(Succeed())

	hrp := getHRP(ctx, g, cluster)
	markDeployed(ctx, t, cluster, hrp.Spec.Version)

	// For operator-managed Calico, Helm deploying the operator is not enough:
	// ClusterCNI waits until calico-system/calico-node rolls out at the step's version.
	g.Consistently(func(g Gomega) {
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.InstallingReason))
	}, "1s", "200ms").Should(Succeed())

	ensureCalicoNodeReady(ctx, t, "calico-system", "docker.io/calico/node:"+hrp.Spec.Version)
	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		g.Expect(got.Status.ObservedVersion).To(Equal(hrp.Spec.Version))
		g.Expect(got.Status.TargetVersion).To(Equal(hrp.Spec.Version))
		g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, cniv1.ReadyCondition)).To(BeTrue())
		g.Expect(meta.IsStatusConditionTrue(got.Status.Conditions, cniv1.UpgradeCompatibleCondition)).To(BeTrue())
		g.Expect(got.OwnerReferences).To(ContainElement(HaveField("Name", cluster.Name)))
	}, eventually...).Should(Succeed())

	// An announced Kubernetes version the cluster already runs is cleared.
	g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), cni)).To(Succeed())
	cni.Annotations = map[string]string{cniv1.NextKubernetesVersionAnnotation: "v1.20.0"}
	g.Expect(envClient.Update(ctx, cni)).To(Succeed())
	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		g.Expect(got.Annotations).ToNot(HaveKey(cniv1.NextKubernetesVersionAnnotation))
	}, eventually...).Should(Succeed())
}

func TestAdoptAndUpgrade(t *testing.T) {
	requireEnvtest(t)
	g := NewWithT(t)
	ctx := context.Background()

	// Cilium installed without Helm, the way a ClusterResourceSet would.
	ds := ciliumDaemonSet("quay.io/cilium/cilium:v1.15.3@sha256:" + sha256Zeros)
	g.Expect(envClient.Create(ctx, ds)).To(Succeed())
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), ds) })

	namespace := newNamespace(ctx, t)
	cluster := newCluster(ctx, t, namespace, map[string]string{"cluster-uuid": "1234"})
	// A ClusterResourceSet that reconciles another add-on doesn't conflict.
	createClusterResourceSet(ctx, t, namespace, "other-addon", addonsv1.ClusterResourceSetStrategyReconcile, configMapManifest())
	cni := newClusterCNI(ctx, t, cluster, cniv1.ClusterCNISpec{
		Type:           "cilium",
		Version:        "1.17",
		ProviderConfig: providerConfig(t, map[string]any{"cni": map[string]any{"chainingMode": "portmap"}}),
	})

	// The takeover installs the running version first.
	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		g.Expect(hrp.Spec.Version).To(Equal("1.15.3"))
		g.Expect(hrp.Annotations).To(HaveKeyWithValue(adoptingAnnotation, "true"))
		values := map[string]any{}
		g.Expect(yaml.Unmarshal([]byte(hrp.Spec.Values), &values)).To(Succeed())
		g.Expect(values).To(HaveKeyWithValue("cni", map[string]any{"chainingMode": "portmap"}))
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.AdoptingReason))
	}, eventually...).Should(Succeed())

	// Then it steps to the latest patch and one minor at a time.
	for _, step := range []string{"1.15.3", "1.15.19", "1.16.19"} {
		markDeployed(ctx, t, cluster, step)
		g.Eventually(func(g Gomega) {
			g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.UpgradingReason))
		}, eventually...).Should(Succeed())
	}
	g.Expect(getHRP(ctx, g, cluster).Annotations).ToNot(HaveKey(adoptingAnnotation))
	markDeployed(ctx, t, cluster, "1.17.18")
	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		g.Expect(got.Status.ObservedVersion).To(Equal("1.17.18"))
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.ReadyReason))
		// Cilium 1.17 is not tested with the envtest Kubernetes version.
		g.Expect(meta.IsStatusConditionFalse(got.Status.Conditions, cniv1.UpgradeCompatibleCondition)).To(BeTrue())
	}, eventually...).Should(Succeed())

	// A downgrade is refused and leaves the release alone.
	g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), cni)).To(Succeed())
	cni.Spec.Version = "1.16"
	g.Expect(envClient.Update(ctx, cni)).To(Succeed())
	g.Eventually(func(g Gomega) {
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.DowngradeRejectedReason))
	}, eventually...).Should(Succeed())
	g.Expect(getHRP(ctx, g, cluster).Spec.Version).To(Equal("1.17.18"))
}

func TestConflictingClusterResourceSet(t *testing.T) {
	requireEnvtest(t)
	g := NewWithT(t)
	ctx := context.Background()

	namespace := newNamespace(ctx, t)
	cluster := newCluster(ctx, t, namespace, map[string]string{"cluster-uuid": "5678"})
	manifest, err := yaml.Marshal(ciliumDaemonSet("quay.io/cilium/cilium:v1.15.3"))
	g.Expect(err).ToNot(HaveOccurred())
	createClusterResourceSet(ctx, t, namespace, "cilium", addonsv1.ClusterResourceSetStrategyReconcile, string(manifest))
	cni := newClusterCNI(ctx, t, cluster, cniv1.ClusterCNISpec{Type: "cilium", Version: "1.15.19"})

	g.Eventually(func(g Gomega) {
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.ConflictingClusterResourceSetReason))
	}, eventually...).Should(Succeed())
	hrp := &helmv1.HelmReleaseProxy{}
	err = envClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: cluster.Name + "-cni"}, hrp)
	g.Expect(client.IgnoreNotFound(err)).To(Succeed())
	g.Expect(err).To(HaveOccurred(), "no HelmReleaseProxy while a ClusterResourceSet keeps applying the CNI")

	// Deleting the conflicting ClusterResourceSet immediately unblocks the ClusterCNI.
	g.Expect(envClient.Delete(ctx, &addonsv1.ClusterResourceSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cilium", Namespace: namespace},
	})).To(Succeed())
	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		g.Expect(hrp.Spec.Version).To(Equal("1.15.19"))
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.InstallingReason))
	}, eventually...).Should(Succeed())
}

func TestCalicoAdoptionWaitsForMigration(t *testing.T) {
	requireEnvtest(t)
	g := NewWithT(t)
	ctx := context.Background()

	// Manifest-based Calico v3.28.2 in kube-system (legacy minor supported by the catalog).
	legacy := calicoDaemonSet("kube-system", "quay.io/calico/node:v3.28.2")
	g.Expect(envClient.Create(ctx, legacy)).To(Succeed())
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), legacy) })

	namespace := newNamespace(ctx, t)
	cluster := newCluster(ctx, t, namespace, nil)
	cni := newClusterCNI(ctx, t, cluster, cniv1.ClusterCNISpec{
		Type:    "calico",
		Version: "3.29",
	})

	// Adoption installs tigera-operator at the detected version first.
	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		g.Expect(hrp.Spec.Version).To(Equal("v3.28.2"))
		g.Expect(hrp.Annotations).To(HaveKeyWithValue(adoptingAnnotation, "true"))
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.AdoptingReason))
	}, "120s", "500ms").Should(Succeed())

	// CAAPH initially reports PreparingToHelmInstall (and even if an adoption
	// install fails transiently), the controller must keep hrp pinned to the
	// detected version v3.28.2 until adoption completes.
	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		hrp.Status.ObservedGeneration = hrp.Generation
		conditions.Set(hrp, metav1.Condition{
			Type:   helmv1.HelmReleaseReadyCondition,
			Status: metav1.ConditionFalse,
			Reason: helmv1.PreparingToHelmInstallReason,
		})
		g.Expect(envClient.Status().Update(ctx, hrp)).To(Succeed())
	}, eventually...).Should(Succeed())
	g.Consistently(func(g Gomega) {
		g.Expect(getHRP(ctx, g, cluster).Spec.Version).To(Equal("v3.28.2"))
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.AdoptingReason))
	}, "1s", "200ms").Should(Succeed())

	// Even after Helm deploys tigera-operator, ClusterCNI must NOT advance to
	// v3.28.5 while kube-system/calico-node still exists.
	markDeployed(ctx, t, cluster, "v3.28.2")
	g.Consistently(func(g Gomega) {
		g.Expect(getHRP(ctx, g, cluster).Spec.Version).To(Equal("v3.28.2"))
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.AdoptingReason))
	}, "1s", "200ms").Should(Succeed())

	// Once tigera-operator creates calico-system/calico-node and removes the
	// legacy DaemonSet, adoption completes and the controller advances to v3.28.5.
	ensureCalicoNodeReady(ctx, t, "calico-system", "docker.io/calico/node:v3.28.2")
	g.Expect(envClient.Delete(ctx, legacy)).To(Succeed())

	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		g.Expect(hrp.Spec.Version).To(Equal("v3.28.5"))
		g.Expect(hrp.Annotations).ToNot(HaveKey(adoptingAnnotation))
		g.Expect(readyReason(ctx, g, cni)).To(Equal(cniv1.UpgradingReason))
	}, "120s", "500ms").Should(Succeed())
}

func TestFailedHopRecoveryAndNodeVersionSkew(t *testing.T) {
	requireEnvtest(t)
	g := NewWithT(t)
	ctx := context.Background()

	// Simulate an HA control plane mid-upgrade (one 1.34 node, one 1.33 node)
	// and a lagging 1.33 worker node.
	cpOld := newNode(ctx, t, "cp-old", "v1.33.0", true)
	cpNew := newNode(ctx, t, "cp-new", "v1.34.0", true)
	workerOld := newNode(ctx, t, "worker-old", "v1.33.0", false)

	namespace := newNamespace(ctx, t)
	cluster := newCluster(ctx, t, namespace, nil)
	// Provide the referenced credentials Secret before creating the ClusterCNI.
	g.Expect(envClient.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "oci-creds", Namespace: namespace},
		Data:       map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)},
	})).To(Succeed())
	cni := newClusterCNI(ctx, t, cluster, cniv1.ClusterCNISpec{
		Type:    "cilium",
		Version: "1.19.10",
		ChartCredentials: &cniv1.ChartCredentials{
			SecretName: "oci-creds",
			Key:        ".dockerconfigjson",
		},
		ChartTLSConfig: &cniv1.ChartTLSConfig{
			InsecureSkipTLSVerify: true,
		},
	})

	// Announce v1.34.0: because cp-old is still on v1.33.0, the annotation must
	// NOT be cleared even though cp-new and the envtest API server are newer.
	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		got.Annotations = map[string]string{cniv1.NextKubernetesVersionAnnotation: "v1.34.0"}
		g.Expect(envClient.Update(ctx, got)).To(Succeed())
	}, eventually...).Should(Succeed())

	// Credentials and TLSConfig are forwarded to the HelmReleaseProxy.
	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		g.Expect(hrp.Spec.Version).To(Equal("1.19.10"))
		g.Expect(hrp.Spec.Credentials).ToNot(BeNil())
		g.Expect(hrp.Spec.Credentials.Secret.Name).To(Equal("oci-creds"))
		g.Expect(hrp.Spec.TLSConfig).ToNot(BeNil())
		g.Expect(hrp.Spec.TLSConfig.InsecureSkipTLSVerify).To(BeTrue())
	}, "120s", "500ms").Should(Succeed())

	// The next-version annotation stays while cp-old is still at v1.33.0, and
	// status.observedNextKubernetesVersion reflects that the controller saw it.
	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		g.Expect(got.Annotations).To(HaveKeyWithValue(cniv1.NextKubernetesVersionAnnotation, "v1.34.0"))
		g.Expect(got.Status.ObservedNextKubernetesVersion).To(Equal("v1.34.0"))
	}, eventually...).Should(Succeed())

	// Transient CAAPH PreparingToHelmInstall state must NOT trigger failed-hop recovery.
	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		hrp.Status.ObservedGeneration = hrp.Generation
		conditions.Set(hrp, metav1.Condition{
			Type:   helmv1.HelmReleaseReadyCondition,
			Status: metav1.ConditionFalse,
			Reason: helmv1.PreparingToHelmInstallReason,
		})
		g.Expect(envClient.Status().Update(ctx, hrp)).To(Succeed())
	}, eventually...).Should(Succeed())
	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		got.Spec.Version = "1.19.11"
		g.Expect(envClient.Update(ctx, got)).To(Succeed())
	}, eventually...).Should(Succeed())
	g.Consistently(func(g Gomega) {
		g.Expect(getHRP(ctx, g, cluster).Spec.Version).To(Equal("1.19.10"))
	}, "1s", "200ms").Should(Succeed())

	// Once CAAPH reports an actual Helm install/upgrade failure, the controller
	// recovers by switching to the updated spec.version 1.19.11.
	g.Eventually(func(g Gomega) {
		hrp := getHRP(ctx, g, cluster)
		hrp.Status.ObservedGeneration = hrp.Generation
		hrp.Status.Status = "failed"
		conditions.Set(hrp, metav1.Condition{
			Type:    helmv1.HelmReleaseReadyCondition,
			Status:  metav1.ConditionFalse,
			Reason:  helmv1.HelmInstallOrUpgradeFailedReason,
			Message: "chart download failed",
		})
		g.Expect(envClient.Status().Update(ctx, hrp)).To(Succeed())
	}, eventually...).Should(Succeed())

	g.Eventually(func(g Gomega) {
		g.Expect(getHRP(ctx, g, cluster).Spec.Version).To(Equal("1.19.11"))
	}, "120s", "500ms").Should(Succeed())

	// Upgrading cp-old to v1.34.0 clears the control plane annotation even while
	// worker-old remains on v1.33.0.
	updateNodeVersion(ctx, t, cpOld, "v1.34.0")
	// Trigger a reconcile by touching the ClusterCNI.
	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		if got.Labels == nil {
			got.Labels = map[string]string{}
		}
		got.Labels["reconcile"] = "1"
		g.Expect(envClient.Update(ctx, got)).To(Succeed())
	}, eventually...).Should(Succeed())

	g.Eventually(func(g Gomega) {
		got := &cniv1.ClusterCNI{}
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(cni), got)).To(Succeed())
		g.Expect(got.Annotations).ToNot(HaveKey(cniv1.NextKubernetesVersionAnnotation))
	}, eventually...).Should(Succeed())
	_ = cpNew
	_ = workerOld
}

func TestRenderInputValidatesKubeProxyReplacementEndpoint(t *testing.T) {
	g := NewWithT(t)
	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "c", Namespace: "default"},
	}
	cni := &cniv1.ClusterCNI{
		Spec: cniv1.ClusterCNISpec{
			Type:                 "cilium",
			KubeProxyReplacement: ptr.To(true),
		},
	}
	_, err := renderInput(cluster, cni, false)
	g.Expect(err).To(MatchError(ContainSubstring("controlPlaneEndpoint")))
}

func TestHelmReleaseProxyFailed(t *testing.T) {
	tests := map[string]struct {
		status string
		reason string
		want   bool
	}{
		"preparing":     {reason: helmv1.PreparingToHelmInstallReason, want: false},
		"pending":       {reason: helmv1.HelmReleasePendingReason, want: false},
		"install fail":  {reason: helmv1.HelmInstallOrUpgradeFailedReason, want: true},
		"status failed": {status: "failed", want: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			hrp := &helmv1.HelmReleaseProxy{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Status:     helmv1.HelmReleaseProxyStatus{ObservedGeneration: 2, Status: tt.status},
			}
			if tt.reason != "" {
				conditions.Set(hrp, metav1.Condition{
					Type:   helmv1.HelmReleaseReadyCondition,
					Status: metav1.ConditionFalse,
					Reason: tt.reason,
				})
			}
			NewWithT(t).Expect(helmReleaseProxyFailed(hrp)).To(Equal(tt.want))
		})
	}
}

func TestImageVersion(t *testing.T) {
	tests := map[string]string{
		"quay.io/cilium/cilium:v1.15.3":                       "1.15.3",
		"quay.io/cilium/cilium:v1.15.3@sha256:" + sha256Zeros: "1.15.3",
		"registry.example.com/cilium-cilium:1.16.2":           "1.16.2",
		"docker.io/calico/node:v3.32.1":                       "3.32.1",
		"localhost:5000/mirror/calico/node:v3.32.1":           "3.32.1",
	}
	for image, want := range tests {
		t.Run(image, func(t *testing.T) {
			g := NewWithT(t)
			v, err := imageVersion(image)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(v.String()).To(Equal(want))
		})
	}
	_, err := imageVersion("quay.io/cilium/cilium@sha256:" + sha256Zeros)
	NewWithT(t).Expect(err).To(MatchError(ContainSubstring("no tag")))
}

const sha256Zeros = "0000000000000000000000000000000000000000000000000000000000000000"

func ciliumDaemonSet(image string) *appsv1.DaemonSet {
	labels := map[string]string{"k8s-app": "cilium"}
	return &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{Name: "cilium", Namespace: "kube-system"},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "cilium-agent", Image: image}}},
			},
		},
	}
}

func calicoDaemonSet(namespace, image string) *appsv1.DaemonSet {
	labels := map[string]string{"k8s-app": "calico-node"}
	return &appsv1.DaemonSet{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{Name: "calico-node", Namespace: namespace},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "calico-node", Image: image}}},
			},
		},
	}
}

func ensureCalicoNodeReady(ctx context.Context, t *testing.T, namespace, image string) {
	t.Helper()
	g := NewWithT(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	_ = envClient.Create(ctx, ns)
	ds := calicoDaemonSet(namespace, image)
	if err := envClient.Create(ctx, ds); err != nil {
		g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(Succeed())
		ds.Spec.Template.Spec.Containers[0].Image = image
		g.Expect(envClient.Update(ctx, ds)).To(Succeed())
	}
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), ds) })
	g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(ds), ds)).To(Succeed())
	ds.Status.ObservedGeneration = ds.Generation
	ds.Status.DesiredNumberScheduled = 1
	ds.Status.UpdatedNumberScheduled = 1
	ds.Status.NumberAvailable = 1
	ds.Status.NumberReady = 1
	ds.Status.NumberUnavailable = 0
	g.Expect(envClient.Status().Update(ctx, ds)).To(Succeed())
}

func newNode(ctx context.Context, t *testing.T, name, kubeletVersion string, controlPlane bool) *corev1.Node {
	t.Helper()
	g := NewWithT(t)
	labels := map[string]string{}
	if controlPlane {
		labels["node-role.kubernetes.io/control-plane"] = ""
	}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	g.Expect(envClient.Create(ctx, n)).To(Succeed())
	t.Cleanup(func() { _ = envClient.Delete(context.Background(), n) })
	updateNodeVersion(ctx, t, n, kubeletVersion)
	return n
}

func updateNodeVersion(ctx context.Context, t *testing.T, n *corev1.Node, kubeletVersion string) {
	t.Helper()
	g := NewWithT(t)
	g.Expect(envClient.Get(ctx, client.ObjectKeyFromObject(n), n)).To(Succeed())
	n.Status.NodeInfo.KubeletVersion = kubeletVersion
	g.Expect(envClient.Status().Update(ctx, n)).To(Succeed())
}

func configMapManifest() string {
	return "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cloud-config\n  namespace: kube-system\n"
}

func createClusterResourceSet(ctx context.Context, t *testing.T, namespace, name string, strategy addonsv1.ClusterResourceSetStrategy, manifest string) {
	t.Helper()
	g := NewWithT(t)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Type:       addonsv1.ClusterResourceSetSecretType,
		StringData: map[string]string{"manifest.yaml": manifest},
	}
	g.Expect(envClient.Create(ctx, secret)).To(Succeed())
	g.Expect(envClient.Create(ctx, &addonsv1.ClusterResourceSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: addonsv1.ClusterResourceSetSpec{
			ClusterSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "cluster-uuid", Operator: metav1.LabelSelectorOpExists},
			}},
			Resources: []addonsv1.ResourceRef{{Kind: string(addonsv1.SecretClusterResourceSetResourceKind), Name: name}},
			Strategy:  string(strategy),
		},
	})).To(Succeed())
}

func providerConfig(t *testing.T, values map[string]any) *apiextensionsv1.JSON {
	t.Helper()
	raw, err := json.Marshal(values)
	NewWithT(t).Expect(err).ToNot(HaveOccurred())
	return &apiextensionsv1.JSON{Raw: raw}
}
