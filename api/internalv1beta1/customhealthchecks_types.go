package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/fluxcd/pkg/apis/kustomize"
)

// CustomHealthCheckSpec defines the desired state of CustomHealthCheck.
type CustomHealthCheckSpec struct {
	Exprs []kustomize.CustomHealthCheck `json:"exprs"`
}

// +genclient
//+kubebuilder:object:root=true

// CustomHealthCheck is the Schema for the bundlesources API.
type CustomHealthCheck struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec CustomHealthCheckSpec `json:"spec,omitempty"`
}

// +kubebuilder:object:root=true

// CustomHealthCheckList contains a list of CustomHealthCheck.
type CustomHealthCheckList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CustomHealthCheck `json:"items"`
}

func init() {
	SchemeBuilder.Register(&CustomHealthCheck{}, &CustomHealthCheckList{})
}
