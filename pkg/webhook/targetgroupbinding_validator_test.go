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
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func mustRawJSON(t *testing.T, v any) runtime.RawExtension {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("failed to marshal test object: %v", err)
	}
	return runtime.RawExtension{Raw: b}
}

func TestTargetGroupBindingValidatorHandle(t *testing.T) {
	const operatorNamespace = "aws-load-balancer-operator"

	scheme := runtime.NewScheme()
	if err := authorizationv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to add authorizationv1 to scheme: %v", err)
	}

	baseTGB := func() map[string]any {
		return map[string]any{
			"apiVersion": "elbv2.k8s.aws/v1beta1",
			"kind":       "TargetGroupBinding",
			"metadata": map[string]any{
				"name":        "my-tgb",
				"namespace":   "tenant-ns",
				"labels":      map[string]any{"ingress.k8s.aws/stack-name": "ns-ing"},
				"annotations": map[string]any{"elbv2.k8s.aws/checkpoint": "v1"},
				"finalizers":  []any{"elbv2.k8s.aws/resources"},
			},
			"spec": map[string]any{
				"targetGroupARN": "arn:aws:elasticloadbalancing:us-east-1:123456789012:targetgroup/tg/0123456789abcdef",
				"serviceRef":     map[string]any{"name": "svc", "port": 80},
			},
		}
	}

	tests := []struct {
		name            string
		version         string
		operation       admissionv1.Operation
		object          runtime.RawExtension
		oldObject       runtime.RawExtension
		userInfo        authenticationv1.UserInfo
		sarAllowed      bool
		sarDenied       bool
		sarErr          error
		expectAllowed   bool
		expectSARCalled bool
		expectCode      int32
		expectMsgSubstr string
	}{
		{
			name:      "allows operand service account on v1beta1 create without SAR",
			version:   "v1beta1",
			operation: admissionv1.Create,
			object:    mustRawJSON(t, baseTGB()),
			userInfo: authenticationv1.UserInfo{
				Username: "system:serviceaccount:aws-load-balancer-operator:aws-load-balancer-controller-cluster",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:aws-load-balancer-operator"},
			},
			expectAllowed:   true,
			expectSARCalled: false,
		},
		{
			name:      "allows operand service account on v1alpha1 spec update without SAR",
			version:   "v1alpha1",
			operation: admissionv1.Update,
			oldObject: mustRawJSON(t, baseTGB()),
			object: func() runtime.RawExtension {
				m := baseTGB()
				m["spec"].(map[string]any)["vpcID"] = "vpc-new"
				return mustRawJSON(t, m)
			}(),
			userInfo: authenticationv1.UserInfo{
				Username: "system:serviceaccount:aws-load-balancer-operator:aws-load-balancer-controller-cluster",
			},
			expectAllowed:   true,
			expectSARCalled: false,
		},
		{
			name:      "allows system:masters user without SAR",
			version:   "v1beta1",
			operation: admissionv1.Create,
			object:    mustRawJSON(t, baseTGB()),
			userInfo: authenticationv1.UserInfo{
				Username: "system:admin",
				Groups:   []string{"system:masters", "system:authenticated"},
			},
			expectAllowed:   true,
			expectSARCalled: false,
		},
		{
			name:      "allows metadata-only finalizer removal by tenant/dedicated-admin without SAR",
			version:   "v1beta1",
			operation: admissionv1.Update,
			oldObject: mustRawJSON(t, baseTGB()),
			object: func() runtime.RawExtension {
				m := baseTGB()
				delete(m["metadata"].(map[string]any), "finalizers")
				return mustRawJSON(t, m)
			}(),
			userInfo: authenticationv1.UserInfo{
				Username: "dedicated-admin-user",
				Groups:   []string{"system:authenticated", "dedicated-admins"},
			},
			expectAllowed:   true,
			expectSARCalled: false,
		},
		{
			name:      "allows metadata-only ownerReferences update by garbage collector without SAR",
			version:   "v1beta1",
			operation: admissionv1.Update,
			oldObject: mustRawJSON(t, baseTGB()),
			object: func() runtime.RawExtension {
				m := baseTGB()
				m["metadata"].(map[string]any)["ownerReferences"] = []any{
					map[string]any{"apiVersion": "v1", "kind": "Service", "name": "svc", "uid": "uid-1"},
				}
				return mustRawJSON(t, m)
			}(),
			userInfo: authenticationv1.UserInfo{
				Username: "system:kube-controller-manager",
				Groups:   []string{"system:authenticated"},
			},
			expectAllowed:   true,
			expectSARCalled: false,
		},
		{
			name:      "allows OpenShift OAuth cluster-admin verified via SubjectAccessReview",
			version:   "v1beta1",
			operation: admissionv1.Create,
			object:    mustRawJSON(t, baseTGB()),
			userInfo: authenticationv1.UserInfo{
				Username: "cluster-admin-user",
				UID:      "uid-123",
				Groups:   []string{"system:authenticated", "system:authenticated:oauth"},
				Extra: map[string]authenticationv1.ExtraValue{
					"scopes.authorization.openshift.io": {"user:full"},
				},
			},
			sarAllowed:      true,
			expectAllowed:   true,
			expectSARCalled: true,
		},
		{
			name:      "denies namespace admin/editor on v1beta1 create",
			version:   "v1beta1",
			operation: admissionv1.Create,
			object:    mustRawJSON(t, baseTGB()),
			userInfo: authenticationv1.UserInfo{
				Username: "tenant-developer",
				Groups:   []string{"system:authenticated", "system:authenticated:oauth"},
			},
			sarAllowed:      false,
			expectAllowed:   false,
			expectSARCalled: true,
			expectCode:      http.StatusForbidden,
			expectMsgSubstr: "managed exclusively by system:serviceaccount:aws-load-balancer-operator:aws-load-balancer-controller-cluster",
		},
		{
			name:      "denies namespace service account on v1alpha1 create",
			version:   "v1alpha1",
			operation: admissionv1.Create,
			object:    mustRawJSON(t, baseTGB()),
			userInfo: authenticationv1.UserInfo{
				Username: "system:serviceaccount:tenant-ns:default",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:tenant-ns"},
			},
			sarAllowed:      false,
			expectAllowed:   false,
			expectSARCalled: true,
			expectCode:      http.StatusForbidden,
			expectMsgSubstr: "system:serviceaccount:tenant-ns:default",
		},
		{
			name:      "denies non-controller kube-system service account on create via SAR",
			version:   "v1beta1",
			operation: admissionv1.Create,
			object:    mustRawJSON(t, baseTGB()),
			userInfo: authenticationv1.UserInfo{
				Username: "system:serviceaccount:kube-system:untrusted-sa",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kube-system"},
			},
			sarAllowed:      false,
			expectAllowed:   false,
			expectSARCalled: true,
			expectCode:      http.StatusForbidden,
		},
		{
			name:      "denies tenant update modifying spec",
			version:   "v1beta1",
			operation: admissionv1.Update,
			oldObject: mustRawJSON(t, baseTGB()),
			object: func() runtime.RawExtension {
				m := baseTGB()
				m["spec"].(map[string]any)["vpcID"] = "vpc-hijacked"
				return mustRawJSON(t, m)
			}(),
			userInfo: authenticationv1.UserInfo{
				Username: "tenant-developer",
			},
			sarAllowed:      false,
			expectAllowed:   false,
			expectSARCalled: true,
			expectCode:      http.StatusForbidden,
		},
		{
			name:      "denies tenant update modifying labels",
			version:   "v1beta1",
			operation: admissionv1.Update,
			oldObject: mustRawJSON(t, baseTGB()),
			object: func() runtime.RawExtension {
				m := baseTGB()
				m["metadata"].(map[string]any)["labels"] = map[string]any{"ingress.k8s.aws/stack-name": "hijacked"}
				return mustRawJSON(t, m)
			}(),
			userInfo: authenticationv1.UserInfo{
				Username: "tenant-developer",
			},
			sarAllowed:      false,
			expectAllowed:   false,
			expectSARCalled: true,
			expectCode:      http.StatusForbidden,
		},
		{
			name:      "denies tenant update modifying annotations",
			version:   "v1beta1",
			operation: admissionv1.Update,
			oldObject: mustRawJSON(t, baseTGB()),
			object: func() runtime.RawExtension {
				m := baseTGB()
				m["metadata"].(map[string]any)["annotations"] = map[string]any{"elbv2.k8s.aws/checkpoint": "hijacked"}
				return mustRawJSON(t, m)
			}(),
			userInfo: authenticationv1.UserInfo{
				Username: "tenant-developer",
			},
			sarAllowed:      false,
			expectAllowed:   false,
			expectSARCalled: true,
			expectCode:      http.StatusForbidden,
		},
		{
			name:      "denies when SAR explicitly sets Denied even if Allowed is true",
			version:   "v1beta1",
			operation: admissionv1.Create,
			object:    mustRawJSON(t, baseTGB()),
			userInfo: authenticationv1.UserInfo{
				Username: "ambiguous-user",
			},
			sarAllowed:      true,
			sarDenied:       true,
			expectAllowed:   false,
			expectSARCalled: true,
			expectCode:      http.StatusForbidden,
		},
		{
			name:      "fails closed when SubjectAccessReview API call errors",
			version:   "v1beta1",
			operation: admissionv1.Create,
			object:    mustRawJSON(t, baseTGB()),
			userInfo: authenticationv1.UserInfo{
				Username: "tenant-developer",
			},
			sarErr:          errors.New("apiserver unavailable"),
			expectAllowed:   false,
			expectSARCalled: true,
			expectCode:      http.StatusInternalServerError,
			expectMsgSubstr: "failed to verify caller authorization",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sarCalled := false
			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						sar, ok := obj.(*authorizationv1.SubjectAccessReview)
						if !ok {
							t.Fatalf("unexpected object created: %T", obj)
						}
						sarCalled = true
						if sar.Spec.User != tc.userInfo.Username {
							t.Errorf("expected SAR user %q, got %q", tc.userInfo.Username, sar.Spec.User)
						}
						if !slices.Equal(sar.Spec.Groups, tc.userInfo.Groups) {
							t.Errorf("expected SAR groups %v, got %v", tc.userInfo.Groups, sar.Spec.Groups)
						}
						if sar.Spec.UID != tc.userInfo.UID {
							t.Errorf("expected SAR UID %q, got %q", tc.userInfo.UID, sar.Spec.UID)
						}
						var wantExtra map[string]authorizationv1.ExtraValue
						if len(tc.userInfo.Extra) > 0 {
							wantExtra = make(map[string]authorizationv1.ExtraValue, len(tc.userInfo.Extra))
							for k, v := range tc.userInfo.Extra {
								wantExtra[k] = authorizationv1.ExtraValue(v)
							}
						}
						if !reflect.DeepEqual(sar.Spec.Extra, wantExtra) {
							t.Errorf("expected SAR Extra %+v, got %+v", wantExtra, sar.Spec.Extra)
						}
						if sar.Spec.ResourceAttributes == nil ||
							sar.Spec.ResourceAttributes.Group != "*" ||
							sar.Spec.ResourceAttributes.Resource != "*" ||
							sar.Spec.ResourceAttributes.Verb != "*" ||
							sar.Spec.ResourceAttributes.Name != "" ||
							sar.Spec.ResourceAttributes.Namespace != "" {
							t.Errorf("unexpected SAR ResourceAttributes: %+v", sar.Spec.ResourceAttributes)
						}
						if tc.sarErr != nil {
							return tc.sarErr
						}
						sar.Status.Allowed = tc.sarAllowed
						sar.Status.Denied = tc.sarDenied
						return nil
					},
				}).
				Build()

			validator := NewTargetGroupBindingValidator(cl, operatorNamespace)
			req := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					UID:       "req-uid",
					Operation: tc.operation,
					Namespace: "tenant-ns",
					Name:      "my-tgb",
					Resource: metav1.GroupVersionResource{
						Group:    "elbv2.k8s.aws",
						Version:  tc.version,
						Resource: "targetgroupbindings",
					},
					Object:    tc.object,
					OldObject: tc.oldObject,
					UserInfo:  tc.userInfo,
				},
			}

			resp := validator.Handle(context.Background(), req)
			if resp.Allowed != tc.expectAllowed {
				t.Fatalf("expected Allowed=%v, got %v (result: %+v)", tc.expectAllowed, resp.Allowed, resp.Result)
			}
			if sarCalled != tc.expectSARCalled {
				t.Errorf("expected SAR called=%v, got %v", tc.expectSARCalled, sarCalled)
			}
			if tc.expectCode != 0 {
				if resp.Result == nil || resp.Result.Code != tc.expectCode {
					t.Errorf("expected status code %d, got %+v", tc.expectCode, resp.Result)
				}
			}
			if tc.expectMsgSubstr != "" {
				if resp.Result == nil || !strings.Contains(resp.Result.Message, tc.expectMsgSubstr) {
					t.Errorf("expected message containing %q, got %+v", tc.expectMsgSubstr, resp.Result)
				}
			}
		})
	}
}
