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

// CustomHealthCheck is the Schema for the customhealthchecks API.
// Those manifests are not read from the Kubernetes API by the controller directly.
// They are fetched in a pre-render stage by the controller and only here for discovery purposes.
// Changes to CustomHealthChecks must be made in the Helm chart.
// Direct changes in the Kubernetes API are ignored.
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
