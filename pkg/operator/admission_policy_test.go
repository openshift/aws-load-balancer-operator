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
	"testing"
	"time"

	arv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	elbv1beta1 "sigs.k8s.io/aws-load-balancer-controller/apis/elbv2/v1beta1"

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

	t.Run("sends Server-Side Apply patches with minimal owned fields and ClusterRole ownerReference", func(t *testing.T) {
		ownerRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{
				Name: awsloadbalancercontroller.ControllerClusterRoleName,
				UID:  "role-uid-1234",
			},
		}

		var patchedKinds []string
		var policyMap map[string]any
		var bindingMap map[string]any

		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(ownerRole).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if patch.Type() != types.ApplyPatchType {
						t.Fatalf("expected ApplyPatchType, got %s", patch.Type())
					}
					patchOpts := &client.PatchOptions{}
					patchOpts.ApplyOptions(opts)
					if patchOpts.FieldManager != admissionPolicyFieldOwner {
						t.Errorf("expected fieldManager %q, got %q", admissionPolicyFieldOwner, patchOpts.FieldManager)
					}
					if patchOpts.Force == nil || !*patchOpts.Force {
						t.Errorf("expected ForceOwnership=true, got %+v", patchOpts.Force)
					}

					raw, err := patch.Data(obj)
					if err != nil {
						t.Fatalf("failed to read patch data: %v", err)
					}
					var decoded map[string]any
					if err := json.Unmarshal(raw, &decoded); err != nil {
						t.Fatalf("failed to decode SSA JSON: %v", err)
					}
					kind, _ := decoded["kind"].(string)
					patchedKinds = append(patchedKinds, kind)
					switch kind {
					case "ValidatingAdmissionPolicy":
						policyMap = decoded
					case "ValidatingAdmissionPolicyBinding":
						bindingMap = decoded
					default:
						t.Fatalf("unexpected SSA kind: %q", kind)
					}
					return nil
				},
			}).
			Build()

		if err := EnsureTargetGroupBindingAdmissionPolicy(context.Background(), cl, operandNamespace); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(patchedKinds) != 2 || patchedKinds[0] != "ValidatingAdmissionPolicy" || patchedKinds[1] != "ValidatingAdmissionPolicyBinding" {
			t.Fatalf("unexpected SSA patch sequence: %v", patchedKinds)
		}

		// Ensure unowned metadata/spec fields (labels, annotations, creationTimestamp, auditAnnotations) are omitted.
		meta, _ := policyMap["metadata"].(map[string]any)
		if _, hasCreationTS := meta["creationTimestamp"]; hasCreationTS {
			t.Errorf("SSA payload must not claim creationTimestamp: %+v", meta)
		}
		if _, hasLabels := meta["labels"]; hasLabels {
			t.Errorf("SSA payload must not claim labels: %+v", meta)
		}
		ownerRefs, _ := meta["ownerReferences"].([]any)
		if len(ownerRefs) != 1 {
			t.Fatalf("expected 1 ownerReference on policy, got %+v", ownerRefs)
		}
		ref0, _ := ownerRefs[0].(map[string]any)
		if ref0["kind"] != "ClusterRole" || ref0["name"] != ownerRole.Name || ref0["uid"] != string(ownerRole.UID) {
			t.Errorf("unexpected ownerReference: %+v", ref0)
		}
		if _, hasBlock := ref0["blockOwnerDeletion"]; hasBlock {
			t.Errorf("ownerReference must omit blockOwnerDeletion: %+v", ref0)
		}

		bindingMeta, _ := bindingMap["metadata"].(map[string]any)
		if len(bindingMeta["ownerReferences"].([]any)) != 1 {
			t.Fatalf("expected 1 ownerReference on binding, got %+v", bindingMeta)
		}
	})

	t.Run("omits ownerReferences when ClusterRole does not exist yet", func(t *testing.T) {
		var policyMap map[string]any
		cl := fake.NewClientBuilder().
			WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					raw, err := patch.Data(obj)
					if err != nil {
						return err
					}
					var decoded map[string]any
					if err := json.Unmarshal(raw, &decoded); err != nil {
						return err
					}
					if decoded["kind"] == "ValidatingAdmissionPolicy" {
						policyMap = decoded
					}
					return nil
				},
			}).
			Build()

		if err := EnsureTargetGroupBindingAdmissionPolicy(context.Background(), cl, operandNamespace); err != nil {
			t.Fatalf("unexpected error when ClusterRole missing: %v", err)
		}
		meta, _ := policyMap["metadata"].(map[string]any)
		if _, hasOwnerRefs := meta["ownerReferences"]; hasOwnerRefs {
			t.Fatalf("expected ownerReferences to be omitted when ClusterRole is absent, got %+v", meta)
		}
	})

	t.Run("propagates Patch errors", func(t *testing.T) {
		cl := fake.NewClientBuilder().
			WithScheme(scheme).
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

	// Create bundled ClusterRole so OwnerReference attachment is exercised against real kube-apiserver.
	bundledRole := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name: awsloadbalancercontroller.ControllerClusterRoleName,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"elbv2.k8s.aws"},
				Resources: []string{"targetgroupbindings"},
				Verbs:     []string{"create", "delete", "get", "list", "patch", "update", "watch"},
			},
		},
	}
	if err := adminClient.Create(ctx, bundledRole); err != nil {
		t.Fatalf("failed to create bundled ClusterRole: %v", err)
	}

	if err := EnsureTargetGroupBindingAdmissionPolicy(ctx, adminClient, operandNamespace); err != nil {
		t.Fatalf("EnsureTargetGroupBindingAdmissionPolicy failed: %v", err)
	}

	// Verify Server-Side Apply idempotency (no resourceVersion churn on repeated calls) and multi-actor coexistence.
	var initialPolicy arv1.ValidatingAdmissionPolicy
	if err := adminClient.Get(ctx, types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}, &initialPolicy); err != nil {
		t.Fatalf("failed to get initial policy: %v", err)
	}
	if len(initialPolicy.OwnerReferences) != 1 || initialPolicy.OwnerReferences[0].UID != bundledRole.UID {
		t.Fatalf("expected ClusterRole ownerReference on policy, got %+v", initialPolicy.OwnerReferences)
	}
	if err := EnsureTargetGroupBindingAdmissionPolicy(ctx, adminClient, operandNamespace); err != nil {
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

	// Re-running operator SSA preserves external actor's labels and auditAnnotations without conflict.
	if err := EnsureTargetGroupBindingAdmissionPolicy(ctx, adminClient, operandNamespace); err != nil {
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

	// Start manager with the policy watch controller to verify self-healing on drift/deletion.
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:         scheme,
		LeaderElection: false,
		Metrics:        metrics.Options{BindAddress: "0"},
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
	otherKubeSystemSA := "system:serviceaccount:kube-system:untrusted-pod"
	oauthClusterAdmin := "oauth-cluster-admin"
	tenantEditorSA := fmt.Sprintf("system:serviceaccount:%s:tenant-editor", tenantNamespace)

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
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: bundledRole.Name},
			Subjects: []rbacv1.Subject{
				{Kind: rbacv1.ServiceAccountKind, Name: awsloadbalancercontroller.ControllerServiceAccountName(), Namespace: operandNamespace},
				{Kind: rbacv1.ServiceAccountKind, Name: "generic-garbage-collector", Namespace: "kube-system"},
				{Kind: rbacv1.ServiceAccountKind, Name: "untrusted-pod", Namespace: "kube-system"},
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
			{APIGroups: []string{"elbv2.k8s.aws"}, Resources: []string{"targetgroupbindings"}, Verbs: []string{"create", "update", "patch", "get", "delete"}},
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
	gcClient := impersonateClient(garbageCollectorServiceAccount, []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:authenticated"})
	untrustedKubeSystemClient := impersonateClient(otherKubeSystemSA, []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:authenticated"})
	oauthAdminClient := impersonateClient(oauthClusterAdmin, []string{"system:authenticated", "system:authenticated:oauth"})

	buildTGB := func(name string) *elbv1beta1.TargetGroupBinding {
		return &elbv1beta1.TargetGroupBinding{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: tenantNamespace,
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

	// Wait until kube-apiserver compiles and enforces the ValidatingAdmissionPolicy against tenant v1beta1 CREATE.
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 15*time.Second, true, func(ctx context.Context) (bool, error) {
		createErr := tenantClient.Create(ctx, buildTGB("tenant-byo-v1beta1"))
		if createErr == nil {
			_ = adminClient.Delete(ctx, buildTGB("tenant-byo-v1beta1"))
			return false, nil
		}
		return apierrors.IsForbidden(createErr) && strings.Contains(createErr.Error(), TargetGroupBindingAdmissionPolicyName), nil
	})
	if err != nil {
		t.Fatalf("ValidatingAdmissionPolicy did not block tenant v1beta1 CREATE: %v", err)
	}

	// Tenant v1alpha1 CREATE must also be denied (apiVersions: ["*"]).
	v1alpha1TGB := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "elbv2.k8s.aws/v1alpha1",
			"kind":       "TargetGroupBinding",
			"metadata": map[string]any{
				"name":      "tenant-byo-v1alpha1",
				"namespace": tenantNamespace,
			},
			"spec": map[string]any{
				"targetGroupARN": "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/tg/0123456789abcdef",
				"serviceRef": map[string]any{
					"name": "svc",
					"port": int64(80),
				},
			},
		},
	}
	v1alpha1TGB.SetGroupVersionKind(schema.GroupVersionKind{Group: "elbv2.k8s.aws", Version: "v1alpha1", Kind: "TargetGroupBinding"})
	if err := tenantClient.Create(ctx, v1alpha1TGB); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), TargetGroupBindingAdmissionPolicyName) {
		t.Fatalf("expected tenant v1alpha1 CREATE to be denied by VAP, got: %v", err)
	}

	// Non-controller kube-system SA must be denied.
	if err := untrustedKubeSystemClient.Create(ctx, buildTGB("untrusted-ks")); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), TargetGroupBindingAdmissionPolicyName) {
		t.Fatalf("expected non-controller kube-system SA CREATE to be denied by VAP, got: %v", err)
	}

	// Operand SA CREATE and UPDATE (adding finalizer) must succeed.
	managedTGB := buildTGB("managed-tgb")
	if err := operandClient.Create(ctx, managedTGB); err != nil {
		t.Fatalf("expected operand SA CREATE to succeed, got: %v", err)
	}
	managedTGB.Finalizers = []string{"elbv2.k8s.aws/resources"}
	if err := operandClient.Update(ctx, managedTGB); err != nil {
		t.Fatalf("expected operand SA UPDATE to succeed, got: %v", err)
	}

	// Tenant UPDATE on managed TGB must be denied, while tenant DELETE remains allowed.
	hijackCopy := managedTGB.DeepCopy()
	hijackCopy.Spec.VpcID = "vpc-hijacked"
	if err := tenantClient.Update(ctx, hijackCopy); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), TargetGroupBindingAdmissionPolicyName) {
		t.Fatalf("expected tenant UPDATE to be denied by VAP, got: %v", err)
	}

	// kube-system garbage-collector UPDATE must succeed.
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(managedTGB), managedTGB); err != nil {
		t.Fatalf("failed to refresh managedTGB: %v", err)
	}
	managedTGB.Annotations = map[string]string{"gc-touch": "true"}
	if err := gcClient.Update(ctx, managedTGB); err != nil {
		t.Fatalf("expected garbage-collector UPDATE to succeed, got: %v", err)
	}

	// OAuth cluster-admin (not in system:masters, authorized via wildcard ClusterRole) can strip finalizers.
	if err := adminClient.Get(ctx, client.ObjectKeyFromObject(managedTGB), managedTGB); err != nil {
		t.Fatalf("failed to refresh managedTGB: %v", err)
	}
	managedTGB.Finalizers = nil
	if err := oauthAdminClient.Update(ctx, managedTGB); err != nil {
		t.Fatalf("expected OAuth cluster-admin finalizer removal to succeed via CEL authorizer, got: %v", err)
	}

	// Tenant DELETE is unblocked so namespace teardown never wedges.
	if err := tenantClient.Delete(ctx, managedTGB); err != nil {
		t.Fatalf("expected tenant DELETE to succeed once finalizers are cleared, got: %v", err)
	}

	// Verify watch controller restores deleted ValidatingAdmissionPolicyBinding automatically via SSA.
	if err := adminClient.Delete(ctx, &arv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName},
	}); err != nil {
		t.Fatalf("failed to delete policy binding: %v", err)
	}
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 10*time.Second, true, func(ctx context.Context) (bool, error) {
		var restored arv1.ValidatingAdmissionPolicyBinding
		if getErr := adminClient.Get(ctx, types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}, &restored); getErr != nil {
			return false, nil
		}
		return len(restored.Spec.ValidationActions) == 1 && restored.Spec.ValidationActions[0] == arv1.Deny, nil
	})
	if err != nil {
		t.Fatalf("watch controller did not restore deleted ValidatingAdmissionPolicyBinding: %v", err)
	}
}
