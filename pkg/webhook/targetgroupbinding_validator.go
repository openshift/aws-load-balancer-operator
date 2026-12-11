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

package webhook

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	// TargetGroupBindingValidatePath is the HTTP path served by the TargetGroupBinding validating webhook.
	TargetGroupBindingValidatePath = "/validate-elbv2-k8s-aws-targetgroupbinding"

	operandServiceAccountName = "aws-load-balancer-controller-cluster"
	systemMastersGroup        = "system:masters"
	kubeSystemSAPrefix        = "system:serviceaccount:kube-system:"
	sarTimeout                = 5 * time.Second
)

//+kubebuilder:webhook:path=/validate-elbv2-k8s-aws-targetgroupbinding,mutating=false,failurePolicy=fail,sideEffects=None,groups=elbv2.k8s.aws,resources=targetgroupbindings,verbs=create;update,versions=v1alpha1;v1beta1,name=vtargetgroupbinding.aws-load-balancer-operator.openshift.io,admissionReviewVersions=v1

// TargetGroupBindingValidator restricts TargetGroupBinding creation and modification
// to the managed aws-load-balancer-controller operand ServiceAccount and cluster administrators.
type TargetGroupBindingValidator struct {
	client                client.Client
	operandServiceAccount string
}

// NewTargetGroupBindingValidator returns a validating admission handler for TargetGroupBinding resources.
func NewTargetGroupBindingValidator(cl client.Client, operandNamespace string) *TargetGroupBindingValidator {
	return &TargetGroupBindingValidator{
		client:                cl,
		operandServiceAccount: fmt.Sprintf("system:serviceaccount:%s:%s", operandNamespace, operandServiceAccountName),
	}
}

// Handle admits TargetGroupBinding create and update requests only from the operand ServiceAccount,
// kube-system control-plane controllers, or cluster administrators.
func (v *TargetGroupBindingValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	user := req.UserInfo

	if user.Username == v.operandServiceAccount {
		return admission.Allowed("operand service account")
	}

	if slices.Contains(user.Groups, systemMastersGroup) {
		return admission.Allowed("system:masters group")
	}

	if strings.HasPrefix(user.Username, kubeSystemSAPrefix) {
		return admission.Allowed("kube-system service account")
	}

	isClusterAdmin, err := v.isClusterAdmin(ctx, req)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to evaluate SubjectAccessReview for TargetGroupBinding request", "user", user.Username)
		return admission.Errored(http.StatusInternalServerError, fmt.Errorf("failed to verify caller authorization: %w", err))
	}
	if isClusterAdmin {
		return admission.Allowed("cluster administrator")
	}

	return admission.Denied(fmt.Sprintf(
		"TargetGroupBinding resources are managed exclusively by %s; direct creation or modification by %q is not permitted",
		v.operandServiceAccount,
		user.Username,
	))
}

func (v *TargetGroupBindingValidator) isClusterAdmin(ctx context.Context, req admission.Request) (bool, error) {
	if v.client == nil {
		return false, fmt.Errorf("kubernetes client is not initialized")
	}

	sarCtx, cancel := context.WithTimeout(ctx, sarTimeout)
	defer cancel()

	var extra map[string]authorizationv1.ExtraValue
	if len(req.UserInfo.Extra) > 0 {
		extra = make(map[string]authorizationv1.ExtraValue, len(req.UserInfo.Extra))
		for k, vals := range req.UserInfo.Extra {
			extra[k] = authorizationv1.ExtraValue(vals)
		}
	}

	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   req.UserInfo.Username,
			Groups: req.UserInfo.Groups,
			UID:    req.UserInfo.UID,
			Extra:  extra,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Verb:     "*",
				Group:    "*",
				Resource: "*",
			},
		},
	}

	if err := v.client.Create(sarCtx, sar); err != nil {
		return false, err
	}

	return sar.Status.Allowed && !sar.Status.Denied, nil
}
