package k8s

import (
	"fmt"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// WorkerServiceAccount keeps the fixture worker separate from legacy cluster bindings.
const WorkerServiceAccount = "forklift-cert-worker"

// NewRole grants the standalone worker access to host leases in the test namespace.
func NewRole(roleName, namespace string) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleName,
			Namespace: namespace,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"coordination.k8s.io"},
				Resources: []string{"leases"},
				Verbs:     []string{"get", "create", "update"},
			},
		},
	}
}

// NewRoleBinding returns a RoleBinding that binds the SA to the Role in the namespace.
func NewRoleBinding(namespace, saName, roleName string) *rbacv1.RoleBinding {
	bindingName := fmt.Sprintf("%s-binding", roleName)
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bindingName,
			Namespace: namespace,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      saName,
				Namespace: namespace,
			},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     roleName,
		},
	}
}
