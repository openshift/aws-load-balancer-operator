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
	"fmt"
	"strconv"

	arv1 "k8s.io/api/admissionregistration/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	arv1apply "k8s.io/client-go/applyconfigurations/admissionregistration/v1"
	metav1apply "k8s.io/client-go/applyconfigurations/meta/v1"

	elbv1beta1 "sigs.k8s.io/aws-load-balancer-controller/apis/elbv2/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openshift/aws-load-balancer-operator/pkg/controllers/awsloadbalancercontroller"
)

const (
	// TargetGroupBindingAdmissionPolicyName is the name of the ValidatingAdmissionPolicy and
	// ValidatingAdmissionPolicyBinding that restrict TargetGroupBinding writes.
	TargetGroupBindingAdmissionPolicyName = "aws-load-balancer-operator-targetgroupbinding-writers"

	targetGroupBindingsResource = "targetgroupbindings"

	admissionPolicyFieldOwner = "aws-load-balancer-operator"

	metadataOnlyUpdateVariable   = "metadataOnlyUpdate"
	metadataOnlyUpdateExpression = "request.operation == 'UPDATE' && " +
		"object.spec == oldObject.spec && " +
		"(has(object.metadata.labels) ? object.metadata.labels : {}) == (has(oldObject.metadata.labels) ? oldObject.metadata.labels : {}) && " +
		"(has(object.metadata.annotations) ? object.metadata.annotations : {}) == (has(oldObject.metadata.annotations) ? oldObject.metadata.annotations : {})"
)

// TargetGroupBindingCRDName is the name of the CustomResourceDefinition that owns the
// TargetGroupBinding admission policy objects for garbage collection on CRD removal.
var TargetGroupBindingCRDName = targetGroupBindingsResource + "." + elbv1beta1.GroupVersion.Group

//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;list;watch;update;patch;delete,resourceNames=aws-load-balancer-operator-targetgroupbinding-writers
//+kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get,resourceNames=targetgroupbindings.elbv2.k8s.aws

// AdmissionPolicyCacheByObject scopes the controller-runtime informer cache for
// ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding to the single managed
// policy name, allowing list/watch RBAC to be restricted via resourceNames.
func AdmissionPolicyCacheByObject() map[client.Object]cache.ByObject {
	nameSelector := fields.OneTermEqualSelector("metadata.name", TargetGroupBindingAdmissionPolicyName)
	return map[client.Object]cache.ByObject{
		&arv1.ValidatingAdmissionPolicy{}:        {Field: nameSelector},
		&arv1.ValidatingAdmissionPolicyBinding{}: {Field: nameSelector},
	}
}

// EnsureTargetGroupBindingAdmissionPolicy reconciles the ValidatingAdmissionPolicy and
// ValidatingAdmissionPolicyBinding via Server-Side Apply so only operator-owned fields are managed.
//
// Both policy objects attach a non-blocking OwnerReference to the targetgroupbindings.elbv2.k8s.aws
// CustomResourceDefinition so Kubernetes garbage collection removes them when the CRD is deleted.
func EnsureTargetGroupBindingAdmissionPolicy(ctx context.Context, cl client.Client, operandNamespace string) error {
	ownerRef, err := ownerTargetGroupBindingCRDRef(ctx, cl)
	if err != nil {
		return fmt.Errorf("failed to resolve owner CustomResourceDefinition %q: %w", TargetGroupBindingCRDName, err)
	}

	operandSA := fmt.Sprintf("system:serviceaccount:%s:%s", operandNamespace, awsloadbalancercontroller.ControllerServiceAccountName())
	for _, cfg := range []runtime.ApplyConfiguration{
		desiredPolicy(operandSA, ownerRef),
		desiredBinding(ownerRef),
	} {
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cfg)
		if err != nil {
			return fmt.Errorf("failed to convert apply configuration: %w", err)
		}
		obj := &unstructured.Unstructured{Object: content}
		if err := cl.Patch(ctx, obj, client.Apply, client.FieldOwner(admissionPolicyFieldOwner), client.ForceOwnership); err != nil {
			return fmt.Errorf("failed to apply %s %q: %w", obj.GetKind(), obj.GetName(), err)
		}
	}

	return nil
}

// SetupTargetGroupBindingAdmissionPolicyController registers a controller that watches the operator's
// ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding (scoped by AdmissionPolicyCacheByObject)
// and re-applies operator-owned fields after cache sync and on subsequent drift or deletion.
func SetupTargetGroupBindingAdmissionPolicyController(mgr ctrl.Manager, operandNamespace string) error {
	cl := mgr.GetClient()
	initCh := make(chan event.GenericEvent, 1)
	initCh <- event.GenericEvent{
		Object: &arv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: TargetGroupBindingAdmissionPolicyName},
		},
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("targetgroupbindingadmissionpolicy").
		For(&arv1.ValidatingAdmissionPolicy{}).
		Watches(&arv1.ValidatingAdmissionPolicyBinding{}, &handler.EnqueueRequestForObject{}).
		WatchesRawSource(source.Channel(initCh, &handler.EnqueueRequestForObject{})).
		Complete(reconcile.Func(func(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
			return reconcile.Result{}, EnsureTargetGroupBindingAdmissionPolicy(ctx, cl, operandNamespace)
		}))
}

func ownerTargetGroupBindingCRDRef(ctx context.Context, cl client.Client) (metav1.OwnerReference, error) {
	var crd apiextensionsv1.CustomResourceDefinition
	if err := cl.Get(ctx, client.ObjectKey{Name: TargetGroupBindingCRDName}, &crd); err != nil {
		return metav1.OwnerReference{}, err
	}
	// Build manually rather than via metav1.NewControllerRef so blockOwnerDeletion stays unset
	// (avoiding a permission check on customresourcedefinitions/finalizers).
	return metav1.OwnerReference{
		APIVersion: apiextensionsv1.SchemeGroupVersion.String(),
		Kind:       "CustomResourceDefinition",
		Name:       crd.Name,
		UID:        crd.UID,
	}, nil
}

func ownerRefApplyConfig(ref metav1.OwnerReference) *metav1apply.OwnerReferenceApplyConfiguration {
	return metav1apply.OwnerReference().
		WithAPIVersion(ref.APIVersion).
		WithKind(ref.Kind).
		WithName(ref.Name).
		WithUID(ref.UID)
}

func desiredPolicy(operandSA string, owner metav1.OwnerReference) *arv1apply.ValidatingAdmissionPolicyApplyConfiguration {
	message := fmt.Sprintf("TargetGroupBinding resources are managed exclusively by %s", operandSA)
	messageExpression := fmt.Sprintf(
		"%s + '; direct creation or modification by ' + request.userInfo.username + ' is not permitted'",
		strconv.Quote(message),
	)

	return arv1apply.ValidatingAdmissionPolicy(TargetGroupBindingAdmissionPolicyName).
		WithOwnerReferences(ownerRefApplyConfig(owner)).
		WithSpec(arv1apply.ValidatingAdmissionPolicySpec().
			WithFailurePolicy(arv1.Fail).
			WithMatchConstraints(arv1apply.MatchResources().
				WithResourceRules(arv1apply.NamedRuleWithOperations().
					WithAPIGroups(elbv1beta1.GroupVersion.Group).
					WithAPIVersions("*").
					WithOperations(arv1.Create, arv1.Update).
					WithResources(targetGroupBindingsResource))).
			WithVariables(arv1apply.Variable().
				WithName(metadataOnlyUpdateVariable).
				WithExpression(metadataOnlyUpdateExpression)).
			WithValidations(arv1apply.Validation().
				WithExpression(fmt.Sprintf(
					"variables.%s || request.userInfo.username == %q || authorizer.group('*').resource('*').check('*').allowed()",
					metadataOnlyUpdateVariable,
					operandSA,
				)).
				WithMessage(message).
				WithMessageExpression(messageExpression).
				WithReason(metav1.StatusReasonForbidden)))
}

func desiredBinding(owner metav1.OwnerReference) *arv1apply.ValidatingAdmissionPolicyBindingApplyConfiguration {
	return arv1apply.ValidatingAdmissionPolicyBinding(TargetGroupBindingAdmissionPolicyName).
		WithOwnerReferences(ownerRefApplyConfig(owner)).
		WithSpec(arv1apply.ValidatingAdmissionPolicyBindingSpec().
			WithPolicyName(TargetGroupBindingAdmissionPolicyName).
			WithValidationActions(arv1.Deny))
}
