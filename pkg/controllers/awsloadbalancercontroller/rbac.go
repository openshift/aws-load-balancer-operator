package awsloadbalancercontroller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"

	albo "github.com/openshift/aws-load-balancer-operator/api/v1"
)

const (
	// ControllerClusterRoleName is the name of the bundled ClusterRole bound to the operand ServiceAccount.
	ControllerClusterRoleName = "aws-load-balancer-operator-controller-role"

	controllerClusterRoleName = ControllerClusterRoleName
)

func (r *AWSLoadBalancerControllerReconciler) ensureClusterRoleAndBinding(ctx context.Context, sa *corev1.ServiceAccount, controller *albo.AWSLoadBalancerController) error {
	exists, err := r.verifyClusterRole(ctx, controllerClusterRoleName)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("cluster role %q doesn't exist", controllerClusterRoleName)
	}

	err = r.ensureClusterRoleBinding(ctx, sa, controller)
	if err != nil {
		return err
	}

	err = r.ensureRole(ctx, controller)
	if err != nil {
		return err
	}

	err = r.ensureRoleBinding(ctx, sa, controller)
	if err != nil {
		return err
	}

	return nil
}
