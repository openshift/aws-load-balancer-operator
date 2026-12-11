/*
Copyright 2026.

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

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	arv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	arv1apply "k8s.io/client-go/applyconfigurations/admissionregistration/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	elbv1beta1 "sigs.k8s.io/aws-load-balancer-controller/apis/elbv2/v1beta1"
	"sigs.k8s.io/yaml"

	"github.com/openshift/aws-load-balancer-operator/pkg/controllers/awsloadbalancercontroller"
)

func TestEnsureTargetGroupBindingAdmissionPolicy_Unit(t *testing.T) {
	const operandNamespace = "aws-load-balancer-operator"

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add clientgoscheme: %v", err)
	}
	if err := arv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add admissionregistration/v1: %v", err)
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add apiextensions/v1: %v", err)
	}

	ownerCRD := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name: TargetGroupBindingCRDName,
			UID:  "crd-uid-1234",
		},
	}

	t.Run("sends Server-Side Apply patches with minimal owned fields and CRD ownerReference", func(t *testing.T) {
		var patchedObjs []*unstructured.Unstructured

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ownerCRD).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if patch != client.Apply {
						t.Fatalf("expected client.Apply patch, got %v", patch.Type())
					}
					patchOpts := &client.PatchOptions{}
					patchOpts.ApplyOptions(opts)
					if patchOpts.FieldManager != admissionPolicyFieldOwner {
						t.Errorf("expected fieldManager %q, got %q", admissionPolicyFieldOwner, patchOpts.FieldManager)
					}
					if patchOpts.Force == nil || !*patchOpts.Force {
						t.Errorf("expected ForceOwnership=true, got %+v", patchOpts.Force)
					}

					u, ok := obj.(*unstructured.Unstructured)
					if !ok {
						t.Fatalf("expected *unstructured.Unstructured target, got %T", obj)
					}
					patchedObjs = append(patchedObjs, u.DeepCopy())
					return nil
				},
			}).
			Build()

		if err := EnsureTargetGroupBindingAdmissionPolicy(context.Background(), cl, operandNamespace); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(patchedObjs) != 2 ||
			patchedObjs[0].GetKind() != "ValidatingAdmissionPolicy" ||
			patchedObjs[1].GetKind() != "ValidatingAdmissionPolicyBinding" {
			t.Fatalf("unexpected SSA patch objects: %+v", patchedObjs)
		}

		for _, u := range patchedObjs {
			if u.GetName() != TargetGroupBindingAdmissionPolicyName {
				t.Errorf("expected name %q, got %q", TargetGroupBindingAdmissionPolicyName, u.GetName())
			}
			meta, _ := u.Object["metadata"].(map[string]any)
			if _, hasCreationTS := meta["creationTimestamp"]; hasCreationTS {
				t.Errorf("SSA payload must not claim creationTimestamp: %+v", meta)
			}
			if _, hasLabels := meta["labels"]; hasLabels {
				t.Errorf("SSA payload must not claim labels: %+v", meta)
			}
			refs := u.GetOwnerReferences()
			if len(refs) != 1 || refs[0].Kind != "CustomResourceDefinition" || refs[0].Name != ownerCRD.Name || refs[0].UID != ownerCRD.UID {
				t.Fatalf("unexpected ownerReferences on %s: %+v", u.GetKind(), refs)
			}
			if refs[0].BlockOwnerDeletion != nil || refs[0].Controller != nil {
				t.Errorf("ownerReference must omit blockOwnerDeletion and controller: %+v", refs[0])
			}
		}
	})

	t.Run("returns error when owner CustomResourceDefinition is missing", func(t *testing.T) {
		cl := fake.NewClientBuilder().WithScheme(scheme).Build()

		err := EnsureTargetGroupBindingAdmissionPolicy(context.Background(), cl, operandNamespace)
		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected NotFound error when CRD is absent, got %v", err)
		}
	})

	t.Run("propagates Patch errors", func(t *testing.T) {
		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ownerCRD).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					return errors.New("ssa failed")
				},
			}).
			Build()

		if err := EnsureTargetGroupBindingAdmissionPolicy(context.Background(), cl, operandNamespace); err == nil {
			t.Fatalf("expected error on SSA failure, got nil")
		}
	})
}

func TestTargetGroupBindingAdmissionPolicy_Envtest(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; skipping envtest ValidatingAdmissionPolicy enforcement test")
	}

	const (
		operandNamespace = "aws-load-balancer-operator"
		tenantNamespace  = "tenant-ns"
	)

	testEnv := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd", "bases"),
		},
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("failed to start envtest: %v", err)
	}
	defer func() {
		if stopErr := testEnv.Stop(); stopErr != nil {
			t.Errorf("failed to stop envtest: %v", stopErr)
		}
	}()

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add clientgoscheme: %v", err)
	}
	if err := arv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add admissionregistration/v1: %v", err)
	}
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add apiextensions/v1: %v", err)
	}
	if err := elbv1beta1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add elbv1beta1: %v", err)
	}

	adminClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("failed to create admin client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, ns := range []string{operandNamespace, tenantNamespace} {
		if err := adminClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatalf("failed to create namespace %s: %v", ns, err)
		}
	}

	var tgbCRD apiextensionsv1.CustomResourceDefinition
	if err := adminClient.Get(ctx, client.ObjectKey{Name: TargetGroupBindingCRDName}, &tgbCRD); err != nil {
		t.Fatalf("failed to get installed TargetGroupBinding CRD: %v", err)
	}

	// Bind the impersonated operator ServiceAccount to the generated config/rbac/role.yaml so the
	// test exercises the exact RBAC shipped in the bundle rather than a hand-written copy.
	roleBytes, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatalf("failed to read generated config/rbac/role.yaml: %v", err)
	}
	operatorRole := &rbacv1.ClusterRole{}
	if err := yaml.Unmarshal(roleBytes, operatorRole); err != nil {
		t.Fatalf("failed to decode config/rbac/role.yaml: %v", err)
	}
	if err := adminClient.Create(ctx, operatorRole); err != nil {
		t.Fatalf("failed to create operator ClusterRole: %v", err)
	}
	operatorCRB := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "operator-admission-policy-rolebinding"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: operatorRole.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: operatorServiceAccountName, Namespace: operandNamespace}},
	}
	if err := adminClient.Create(ctx, operatorCRB); err != nil {
		t.Fatalf("failed to create operator ClusterRoleBinding: %v", err)
	}

	operatorCfg := rest.CopyConfig(cfg)
	operatorCfg.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%s:%s", operandNamespace, operatorServiceAccountName),
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + operandNamespace, "system:authenticated"},
	}
	operatorClient, err := client.New(operatorCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("failed to create operator client: %v", err)
	}

	if err := EnsureTargetGroupBindingAdmissionPolicy(ctx, operatorClient, operandNamespace); err != nil {
		t.Fatalf("EnsureTargetGroupBindingAdmissionPolicy with least-privilege operator SA failed: %v", err)
	}

	// Verify Server-Side Apply idempotency and multi-actor coexistence.
	var initialPolicy arv1.ValidatingAdmissionPolicy
	if err := adminClient.Get(ctx, types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}, &initialPolicy); err != nil {
		t.Fatalf("failed to get initial policy: %v", err)
	}
	if len(initialPolicy.OwnerReferences) != 1 ||
		initialPolicy.OwnerReferences[0].Kind != "CustomResourceDefinition" ||
		initialPolicy.OwnerReferences[0].Name != TargetGroupBindingCRDName ||
		initialPolicy.OwnerReferences[0].UID != tgbCRD.UID {
		t.Fatalf("expected CRD ownerReference on policy, got %+v", initialPolicy.OwnerReferences)
	}
	if err := EnsureTargetGroupBindingAdmissionPolicy(ctx, operatorClient, operandNamespace); err != nil {
		t.Fatalf("idempotent EnsureTargetGroupBindingAdmissionPolicy failed: %v", err)
	}
	var secondPolicy arv1.ValidatingAdmissionPolicy
	if err := adminClient.Get(ctx, types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}, &secondPolicy); err != nil {
		t.Fatalf("failed to get policy after idempotent apply: %v", err)
	}
	if secondPolicy.ResourceVersion != initialPolicy.ResourceVersion {
		t.Fatalf("expected stable resourceVersion on idempotent SSA (%s != %s)", secondPolicy.ResourceVersion, initialPolicy.ResourceVersion)
	}

	// Simulate an external actor managing labels and auditAnnotations via SSA without conflict.
	externalApply := arv1apply.ValidatingAdmissionPolicy(TargetGroupBindingAdmissionPolicyName).
		WithLabels(map[string]string{"compliance.example.io/managed": "true"}).
		WithSpec(arv1apply.ValidatingAdmissionPolicySpec().
			WithAuditAnnotations(arv1apply.AuditAnnotation().
				WithKey("audit-user").
				WithValueExpression("request.userInfo.username"),
			),
		)
	extBytes, err := json.Marshal(externalApply)
	if err != nil {
		t.Fatalf("failed to marshal external SSA: %v", err)
	}
	if err := adminClient.Patch(ctx, &arv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName},
	}, client.RawPatch(types.ApplyPatchType, extBytes), client.FieldOwner("external-compliance-agent")); err != nil {
		t.Fatalf("external actor SSA failed: %v", err)
	}

	if err := EnsureTargetGroupBindingAdmissionPolicy(ctx, operatorClient, operandNamespace); err != nil {
		t.Fatalf("EnsureTargetGroupBindingAdmissionPolicy after external actor edit failed: %v", err)
	}
	var mergedPolicy arv1.ValidatingAdmissionPolicy
	if err := adminClient.Get(ctx, types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}, &mergedPolicy); err != nil {
		t.Fatalf("failed to get merged policy: %v", err)
	}
	if mergedPolicy.Labels["compliance.example.io/managed"] != "true" {
		t.Fatalf("expected external label to be preserved, got %+v", mergedPolicy.Labels)
	}
	if len(mergedPolicy.Spec.AuditAnnotations) != 1 || mergedPolicy.Spec.AuditAnnotations[0].Key != "audit-user" {
		t.Fatalf("expected external auditAnnotation to be preserved, got %+v", mergedPolicy.Spec.AuditAnnotations)
	}

	// Delete both objects before starting the manager to verify post-cache-sync initial reconciliation.
	if err := adminClient.Delete(ctx, &arv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName}}); err != nil {
		t.Fatalf("failed to delete policy prior to manager start: %v", err)
	}
	if err := adminClient.Delete(ctx, &arv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName}}); err != nil {
		t.Fatalf("failed to delete binding prior to manager start: %v", err)
	}

	// Start manager mirroring main.go's uncached client and scoped ByObject field-selector cache,
	// running as the least-privilege operator SA.
	mgr, err := ctrl.NewManager(operatorCfg, ctrl.Options{
		Scheme:         scheme,
		LeaderElection: false,
		Metrics:        metrics.Options{BindAddress: "0"},
		NewClient: func(config *rest.Config, options client.Options) (client.Client, error) {
			options.Cache = nil
			return client.New(config, options)
		},
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{
				operandNamespace: {},
			},
			ByObject:                    AdmissionPolicyCacheByObject(),
			DefaultEnableWatchBookmarks: ptr.To(true),
		},
	})
	if err != nil {
		t.Fatalf("failed to create manager: %v", err)
	}
	if err := SetupTargetGroupBindingAdmissionPolicyController(mgr, operandNamespace); err != nil {
		t.Fatalf("failed to set up policy controller: %v", err)
	}
	go func() {
		_ = mgr.Start(ctx)
	}()

	operandSAUsername := fmt.Sprintf("system:serviceaccount:%s:%s", operandNamespace, awsloadbalancercontroller.ControllerServiceAccountName())
	oauthClusterAdmin := "oauth-cluster-admin"
	tenantEditorSA := fmt.Sprintf("system:serviceaccount:%s:tenant-editor", tenantNamespace)

	tgbClusterRole := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "operand-tgb-role"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{elbv1beta1.GroupVersion.Group}, Resources: []string{targetGroupBindingsResource}, Verbs: []string{"create", "delete", "get", "list", "patch", "update", "watch"}},
		},
	}
	if err := adminClient.Create(ctx, tgbClusterRole); err != nil {
		t.Fatalf("failed to create operand TGB ClusterRole: %v", err)
	}
	wildcardRole := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: "test-wildcard-cluster-admin"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: []string{"*"}},
		},
	}
	if err := adminClient.Create(ctx, wildcardRole); err != nil {
		t.Fatalf("failed to create wildcard ClusterRole: %v", err)
	}

	for _, crb := range []*rbacv1.ClusterRoleBinding{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "operand-tgb"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: tgbClusterRole.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Name: awsloadbalancercontroller.ControllerServiceAccountName(), Namespace: operandNamespace},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "oauth-cluster-admin-binding"},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: wildcardRole.Name},
			Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: oauthClusterAdmin}},
		},
	} {
		if err := adminClient.Create(ctx, crb); err != nil {
			t.Fatalf("failed to create ClusterRoleBinding %s: %v", crb.Name, err)
		}
	}

	tenantRole := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-tgb-edit", Namespace: tenantNamespace},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{elbv1beta1.GroupVersion.Group}, Resources: []string{targetGroupBindingsResource}, Verbs: []string{"create", "update", "patch", "get", "delete"}},
		},
	}
	if err := adminClient.Create(ctx, tenantRole); err != nil {
		t.Fatalf("failed to create tenant Role: %v", err)
	}
	tenantRB := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-tgb-edit", Namespace: tenantNamespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: tenantRole.Name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: "tenant-editor", Namespace: tenantNamespace}},
	}
	if err := adminClient.Create(ctx, tenantRB); err != nil {
		t.Fatalf("failed to create tenant RoleBinding: %v", err)
	}

	impersonateClient := func(username string, groups []string) client.Client {
		t.Helper()
		impCfg := rest.CopyConfig(cfg)
		impCfg.Impersonate = rest.ImpersonationConfig{
			UserName: username,
			Groups:   groups,
		}
		c, err := client.New(impCfg, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatalf("failed to create impersonated client for %s: %v", username, err)
		}
		return c
	}

	tenantClient := impersonateClient(tenantEditorSA, []string{"system:serviceaccounts", "system:serviceaccounts:" + tenantNamespace, "system:authenticated"})
	operandClient := impersonateClient(operandSAUsername, []string{"system:serviceaccounts", "system:serviceaccounts:" + operandNamespace, "system:authenticated"})
	oauthAdminClient := impersonateClient(oauthClusterAdmin, []string{"system:authenticated", "system:authenticated:oauth"})

	var seq atomic.Int64
	buildTGB := func(prefix string) *elbv1beta1.TargetGroupBinding {
		return &elbv1beta1.TargetGroupBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:        fmt.Sprintf("%s-%d", prefix, seq.Add(1)),
				Namespace:   tenantNamespace,
				Labels:      map[string]string{"ingress.k8s.aws/stack-name": "ns-ing"},
				Annotations: map[string]string{"elbv2.k8s.aws/checkpoint": "v1"},
				Finalizers:  []string{"elbv2.k8s.aws/resources"},
			},
			Spec: elbv1beta1.TargetGroupBindingSpec{
				TargetGroupARN: "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/tg/0123456789abcdef",
				ServiceRef: elbv1beta1.ServiceReference{
					Name: "svc",
					Port: intstr.FromInt(80),
				},
			},
		}
	}

	waitForTenantCreateDenied := func(t *testing.T) {
		t.Helper()
		pollErr := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
			probe := buildTGB("probe")
			probe.Finalizers = nil
			createErr := tenantClient.Create(ctx, probe)
			if createErr == nil {
				_ = adminClient.Delete(ctx, probe)
				return false, nil
			}
			return apierrors.IsForbidden(createErr) && strings.Contains(createErr.Error(), TargetGroupBindingAdmissionPolicyName), nil
		})
		if pollErr != nil {
			t.Fatalf("ValidatingAdmissionPolicy did not enforce tenant CREATE denial: %v", pollErr)
		}
	}

	// Confirms the post-cache-sync initial reconciliation restored both deleted policy objects and activated enforcement.
	waitForTenantCreateDenied(t)

	// Owner ServiceAccount object used for ownerReferences metadata-only update tests.
	ownerCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "owner-cm", Namespace: tenantNamespace},
	}
	if err := adminClient.Create(ctx, ownerCM); err != nil {
		t.Fatalf("failed to create owner ConfigMap: %v", err)
	}

	seedManagedTGB := func(t *testing.T) *elbv1beta1.TargetGroupBinding {
		t.Helper()
		tgb := buildTGB("managed")
		if err := operandClient.Create(ctx, tgb); err != nil {
			t.Fatalf("failed to seed managed TGB via operand SA: %v", err)
		}
		t.Cleanup(func() {
			latest := &elbv1beta1.TargetGroupBinding{}
			if getErr := adminClient.Get(ctx, client.ObjectKeyFromObject(tgb), latest); getErr == nil {
				if len(latest.Finalizers) > 0 {
					latest.Finalizers = nil
					_ = adminClient.Update(ctx, latest)
				}
				_ = adminClient.Delete(ctx, latest)
			}
		})
		return tgb
	}

	t.Run("admission matrix", func(t *testing.T) {
		cases := []struct {
			name        string
			run         func(t *testing.T) error
			expectAllow bool
		}{
			{
				name: "tenant CREATE v1beta1 denied",
				run: func(t *testing.T) error {
					tgb := buildTGB("tenant-create")
					tgb.Finalizers = nil
					return tenantClient.Create(ctx, tgb)
				},
				expectAllow: false,
			},
			{
				name: "tenant CREATE v1alpha1 denied",
				run: func(t *testing.T) error {
					u := &unstructured.Unstructured{
						Object: map[string]any{
							"apiVersion": "elbv2.k8s.aws/v1alpha1",
							"kind":       "TargetGroupBinding",
							"metadata": map[string]any{
								"name":      fmt.Sprintf("tenant-v1alpha1-%d", seq.Add(1)),
								"namespace": tenantNamespace,
							},
							"spec": map[string]any{
								"targetGroupARN": "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/tg/0123456789abcdef",
								"serviceRef":     map[string]any{"name": "svc", "port": int64(80)},
							},
						},
					}
					u.SetGroupVersionKind(schema.GroupVersionKind{Group: elbv1beta1.GroupVersion.Group, Version: "v1alpha1", Kind: "TargetGroupBinding"})
					return tenantClient.Create(ctx, u)
				},
				expectAllow: false,
			},
			{
				name: "operand SA CREATE and spec/label/annotation UPDATE allowed",
				run: func(t *testing.T) error {
					tgb := seedManagedTGB(t)
					tgb.Spec.VpcID = "vpc-12345"
					tgb.Labels["ingress.k8s.aws/stack-name"] = "ns-ing-updated"
					tgb.Annotations["elbv2.k8s.aws/checkpoint"] = "v2"
					return operandClient.Update(ctx, tgb)
				},
				expectAllow: true,
			},
			{
				name: "OAuth wildcard cluster-admin CREATE and spec UPDATE allowed",
				run: func(t *testing.T) error {
					tgb := buildTGB("admin-create")
					tgb.Finalizers = nil
					if err := oauthAdminClient.Create(ctx, tgb); err != nil {
						return err
					}
					defer func() { _ = adminClient.Delete(ctx, tgb) }()
					tgb.Spec.VpcID = "vpc-admin"
					return oauthAdminClient.Update(ctx, tgb)
				},
				expectAllow: true,
			},
			{
				name: "tenant UPDATE changing spec denied",
				run: func(t *testing.T) error {
					tgb := seedManagedTGB(t)
					tgb.Spec.VpcID = "vpc-hijacked"
					return tenantClient.Update(ctx, tgb)
				},
				expectAllow: false,
			},
			{
				name: "tenant UPDATE changing labels denied",
				run: func(t *testing.T) error {
					tgb := seedManagedTGB(t)
					tgb.Labels["ingress.k8s.aws/stack-name"] = "other-ns-other-ing"
					return tenantClient.Update(ctx, tgb)
				},
				expectAllow: false,
			},
			{
				name: "tenant UPDATE changing annotations denied",
				run: func(t *testing.T) error {
					tgb := seedManagedTGB(t)
					tgb.Annotations["elbv2.k8s.aws/checkpoint"] = "tampered"
					return tenantClient.Update(ctx, tgb)
				},
				expectAllow: false,
			},
			{
				name: "tenant UPDATE removing finalizers only (metadataOnlyUpdate) allowed",
				run: func(t *testing.T) error {
					tgb := seedManagedTGB(t)
					tgb.Finalizers = nil
					return tenantClient.Update(ctx, tgb)
				},
				expectAllow: true,
			},
			{
				name: "tenant UPDATE changing ownerReferences only (metadataOnlyUpdate) allowed",
				run: func(t *testing.T) error {
					tgb := seedManagedTGB(t)
					tgb.OwnerReferences = []metav1.OwnerReference{
						{
							APIVersion: "v1",
							Kind:       "ConfigMap",
							Name:       ownerCM.Name,
							UID:        ownerCM.UID,
						},
					}
					return tenantClient.Update(ctx, tgb)
				},
				expectAllow: true,
			},
			{
				name: "tenant DELETE allowed",
				run: func(t *testing.T) error {
					tgb := seedManagedTGB(t)
					tgb.Finalizers = nil
					if err := tenantClient.Update(ctx, tgb); err != nil {
						return err
					}
					return tenantClient.Delete(ctx, tgb)
				},
				expectAllow: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				opErr := tc.run(t)
				if tc.expectAllow {
					if opErr != nil {
						t.Fatalf("expected request to be allowed, got: %v", opErr)
					}
					return
				}
				if !apierrors.IsForbidden(opErr) || !strings.Contains(opErr.Error(), TargetGroupBindingAdmissionPolicyName) {
					t.Fatalf("expected Forbidden denial from %s, got: %v", TargetGroupBindingAdmissionPolicyName, opErr)
				}
			})
		}
	})

	t.Run("self-healing on drift and deletion", func(t *testing.T) {
		t.Run("restores deleted ValidatingAdmissionPolicyBinding and resumes enforcement", func(t *testing.T) {
			if err := adminClient.Delete(ctx, &arv1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName},
			}); err != nil {
				t.Fatalf("failed to delete policy binding: %v", err)
			}
			err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
				var restored arv1.ValidatingAdmissionPolicyBinding
				if getErr := adminClient.Get(ctx, types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}, &restored); getErr != nil {
					return false, nil
				}
				return len(restored.Spec.ValidationActions) == 1 && restored.Spec.ValidationActions[0] == arv1.Deny, nil
			})
			if err != nil {
				t.Fatalf("watch controller did not restore deleted ValidatingAdmissionPolicyBinding: %v", err)
			}
			waitForTenantCreateDenied(t)
		})

		t.Run("restores deleted ValidatingAdmissionPolicy and resumes enforcement", func(t *testing.T) {
			if err := adminClient.Delete(ctx, &arv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName},
			}); err != nil {
				t.Fatalf("failed to delete policy: %v", err)
			}
			err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
				var restored arv1.ValidatingAdmissionPolicy
				if getErr := adminClient.Get(ctx, types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}, &restored); getErr != nil {
					return false, nil
				}
				return restored.Spec.FailurePolicy != nil && *restored.Spec.FailurePolicy == arv1.Fail, nil
			})
			if err != nil {
				t.Fatalf("watch controller did not restore deleted ValidatingAdmissionPolicy: %v", err)
			}
			waitForTenantCreateDenied(t)
		})

		t.Run("reverts tampered owned fields (failurePolicy and validation expression) and resumes enforcement", func(t *testing.T) {
			tamperApply := arv1apply.ValidatingAdmissionPolicy(TargetGroupBindingAdmissionPolicyName).
				WithSpec(arv1apply.ValidatingAdmissionPolicySpec().
					WithFailurePolicy(arv1.Ignore).
					WithMatchConstraints(arv1apply.MatchResources().
						WithResourceRules(arv1apply.NamedRuleWithOperations().
							WithAPIGroups(elbv1beta1.GroupVersion.Group).
							WithAPIVersions("*").
							WithOperations(arv1.Create, arv1.Update).
							WithResources(targetGroupBindingsResource))).
					WithValidations(arv1apply.Validation().WithExpression("true")))
			tamperBytes, err := json.Marshal(tamperApply)
			if err != nil {
				t.Fatalf("failed to marshal tamper apply: %v", err)
			}
			if err := adminClient.Patch(ctx, &arv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName},
			}, client.RawPatch(types.ApplyPatchType, tamperBytes), client.FieldOwner("tamper-actor"), client.ForceOwnership); err != nil {
				t.Fatalf("failed to tamper with policy: %v", err)
			}

			err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
				var current arv1.ValidatingAdmissionPolicy
				if getErr := adminClient.Get(ctx, types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}, &current); getErr != nil {
					return false, nil
				}
				return current.Spec.FailurePolicy != nil &&
					*current.Spec.FailurePolicy == arv1.Fail &&
					len(current.Spec.Validations) == 1 &&
					current.Spec.Validations[0].Expression != "true", nil
			})
			if err != nil {
				t.Fatalf("watch controller did not revert tampered policy fields: %v", err)
			}
			waitForTenantCreateDenied(t)
		})
	})
}
