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
	"fmt"
	"strconv"

	arv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	arv1apply "k8s.io/client-go/applyconfigurations/admissionregistration/v1"
	metav1apply "k8s.io/client-go/applyconfigurations/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openshift/aws-load-balancer-operator/pkg/controllers/awsloadbalancercontroller"
)

const (
	// TargetGroupBindingAdmissionPolicyName is the name of the ValidatingAdmissionPolicy and
	// ValidatingAdmissionPolicyBinding that restrict TargetGroupBinding writes.
	TargetGroupBindingAdmissionPolicyName = "aws-load-balancer-operator-targetgroupbinding-writers"

	admissionPolicyFieldOwner         = "aws-load-balancer-operator"
	garbageCollectorServiceAccount    = "system:serviceaccount:kube-system:generic-garbage-collector"
	namespaceControllerServiceAccount = "system:serviceaccount:kube-system:namespace-controller"
)

//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;list;watch;create;update;patch;delete

// EnsureTargetGroupBindingAdmissionPolicy reconciles the ValidatingAdmissionPolicy and
// ValidatingAdmissionPolicyBinding via Server-Side Apply so only operator-owned fields are managed
// while allowing other cluster actors to manage labels, annotations, or audit settings without conflict.
//
// When the bundled ClusterRole (aws-load-balancer-operator-controller-role) exists, a non-blocking
// OwnerReference is applied to both cluster-scoped policy objects so Kubernetes garbage collection
// removes them automatically when OLM uninstalls the operator.
func EnsureTargetGroupBindingAdmissionPolicy(ctx context.Context, cl client.Client, operandNamespace string) error {
	ownerRef, err := resolveOwnerClusterRoleRef(ctx, cl)
	if err != nil {
		return fmt.Errorf("failed to resolve owner ClusterRole %q: %w", awsloadbalancercontroller.ControllerClusterRoleName, err)
	}

	policyApplyCfg := desiredTargetGroupBindingPolicyApplyConfig(operandNamespace, ownerRef)
	if err := serverSideApply(ctx, cl, &arv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName},
	}, policyApplyCfg); err != nil {
		return fmt.Errorf("failed to apply ValidatingAdmissionPolicy %q: %w", TargetGroupBindingAdmissionPolicyName, err)
	}

	bindingApplyCfg := desiredTargetGroupBindingPolicyBindingApplyConfig(ownerRef)
	if err := serverSideApply(ctx, cl, &arv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName},
	}, bindingApplyCfg); err != nil {
		return fmt.Errorf("failed to apply ValidatingAdmissionPolicyBinding %q: %w", TargetGroupBindingAdmissionPolicyName, err)
	}

	return nil
}

// SetupTargetGroupBindingAdmissionPolicyController registers a controller that watches the operator's
// ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding and re-applies owned fields on drift or deletion.
func SetupTargetGroupBindingAdmissionPolicyController(mgr ctrl.Manager, operandNamespace string) error {
	reconciler := &targetGroupBindingAdmissionPolicyReconciler{
		client:           mgr.GetClient(),
		operandNamespace: operandNamespace,
	}

	hasPolicyName := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == TargetGroupBindingAdmissionPolicyName
	})

	enqueuePolicy := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: TargetGroupBindingAdmissionPolicyName}}}
	})

	return ctrl.NewControllerManagedBy(mgr).
		Named("targetgroupbindingadmissionpolicy").
		For(&arv1.ValidatingAdmissionPolicy{}, builder.WithPredicates(hasPolicyName)).
		Watches(&arv1.ValidatingAdmissionPolicyBinding{}, enqueuePolicy, builder.WithPredicates(hasPolicyName)).
		Complete(reconciler)
}

type targetGroupBindingAdmissionPolicyReconciler struct {
	client           client.Client
	operandNamespace string
}

func (r *targetGroupBindingAdmissionPolicyReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	if err := EnsureTargetGroupBindingAdmissionPolicy(ctx, r.client, r.operandNamespace); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

func resolveOwnerClusterRoleRef(ctx context.Context, cl client.Client) (*metav1apply.OwnerReferenceApplyConfiguration, error) {
	var cr rbacv1.ClusterRole
	err := cl.Get(ctx, types.NamespacedName{Name: awsloadbalancercontroller.ControllerClusterRoleName}, &cr)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.FromContext(ctx).Info("bundled ClusterRole not found; applying ValidatingAdmissionPolicy without owner reference",
				"clusterRole", awsloadbalancercontroller.ControllerClusterRoleName)
			return nil, nil
		}
		return nil, err
	}
	if cr.UID == "" {
		return nil, nil
	}

	return metav1apply.OwnerReference().
		WithAPIVersion(rbacv1.SchemeGroupVersion.String()).
		WithKind("ClusterRole").
		WithName(cr.Name).
		WithUID(cr.UID), nil
}

func desiredTargetGroupBindingPolicyApplyConfig(operandNamespace string, ownerRef *metav1apply.OwnerReferenceApplyConfiguration) *arv1apply.ValidatingAdmissionPolicyApplyConfiguration {
	operandSA := fmt.Sprintf("system:serviceaccount:%s:%s", operandNamespace, awsloadbalancercontroller.ControllerServiceAccountName())
	expression := fmt.Sprintf(
		"request.userInfo.username in [%s, %s, %s] || authorizer.group('*').resource('*').check('*').allowed()",
		strconv.Quote(operandSA),
		strconv.Quote(garbageCollectorServiceAccount),
		strconv.Quote(namespaceControllerServiceAccount),
	)
	message := fmt.Sprintf("TargetGroupBinding resources are managed exclusively by %s", operandSA)
	messageExpression := fmt.Sprintf(
		"%s + '; direct creation or modification by ' + request.userInfo.username + ' is not permitted'",
		strconv.Quote(message),
	)

	policy := arv1apply.ValidatingAdmissionPolicy(TargetGroupBindingAdmissionPolicyName).
		WithSpec(arv1apply.ValidatingAdmissionPolicySpec().
			WithFailurePolicy(arv1.Fail).
			WithMatchConstraints(arv1apply.MatchResources().
				WithResourceRules(arv1apply.NamedRuleWithOperations().
					WithAPIGroups("elbv2.k8s.aws").
					WithAPIVersions("*").
					WithOperations(arv1.Create, arv1.Update).
					WithResources("targetgroupbindings"),
				),
			).
			WithValidations(arv1apply.Validation().
				WithExpression(expression).
				WithMessage(message).
				WithMessageExpression(messageExpression).
				WithReason(metav1.StatusReasonForbidden),
			),
		)

	if ownerRef != nil {
		policy.WithOwnerReferences(ownerRef)
	}
	return policy
}

func desiredTargetGroupBindingPolicyBindingApplyConfig(ownerRef *metav1apply.OwnerReferenceApplyConfiguration) *arv1apply.ValidatingAdmissionPolicyBindingApplyConfiguration {
	binding := arv1apply.ValidatingAdmissionPolicyBinding(TargetGroupBindingAdmissionPolicyName).
		WithSpec(arv1apply.ValidatingAdmissionPolicyBindingSpec().
			WithPolicyName(TargetGroupBindingAdmissionPolicyName).
			WithValidationActions(arv1.Deny),
		)

	if ownerRef != nil {
		binding.WithOwnerReferences(ownerRef)
	}
	return binding
}

func serverSideApply(ctx context.Context, cl client.Client, target client.Object, applyCfg any) error {
	payload, err := json.Marshal(applyCfg)
	if err != nil {
		return fmt.Errorf("failed to marshal apply configuration: %w", err)
	}

	return cl.Patch(
		ctx,
		target,
		client.RawPatch(types.ApplyPatchType, payload),
		client.FieldOwner(admissionPolicyFieldOwner),
		client.ForceOwnership,
	)
}
