package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition types of SecretsEngine status.
const (
	// SecretsEngineCondReady reports whether the operator pod reaches an
	// unlocked engine.
	SecretsEngineCondReady = "Ready"
	// SecretsEngineCondIdentityReady reports whether the public keys of Varroa
	// are in the status.
	SecretsEngineCondIdentityReady = "IdentityReady"
)

// Reasons of the Ready condition of SecretsEngine.
const (
	SecretsEngineReasonReachable         = "Reachable"
	SecretsEngineReasonNotChecked        = "NotChecked"
	SecretsEngineReasonEngineLocked      = "EngineLocked"
	SecretsEngineReasonEngineUnreachable = "EngineUnreachable"
	SecretsEngineReasonTLSFailed         = "TLSFailed"
	SecretsEngineReasonSpecInvalid       = "SpecInvalid"
)

// Reasons of the IdentityReady condition of SecretsEngine.
const (
	SecretsEngineReasonKeysPublished    = "KeysPublished"
	SecretsEngineReasonKeySecretInvalid = "KeySecretInvalid"
	SecretsEngineReasonIssuerInvalid    = "IssuerInvalid"
	SecretsEngineReasonCoreUnavailable  = "CoreUnavailable"
)

// AnnotationRotateIdentityKey asks for one rotation of the identity key. Each
// new value starts one rotation.
const AnnotationRotateIdentityKey = "varroa.dev/rotate-identity-key"

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=sen
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="READY",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="REASON",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].reason"
// +kubebuilder:printcolumn:name="LAST CHECK",type="date",JSONPath=".status.lastCheckTime"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"

// SecretsEngine is the secrets engine of a cluster. Varroa reads each secret
// from it at the moment of use, and stores no value.
type SecretsEngine struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   SecretsEngineSpec   `json:"spec"`
	Status SecretsEngineStatus `json:"status,omitempty"`
}

// SecretsEngineSpec holds one provider block and the settings of each provider.
// +kubebuilder:validation:XValidation:rule="[has(self.openbao)].filter(x, x).size() == 1",message="exactly one provider block is required: openbao"
type SecretsEngineSpec struct {
	// Audience is the aud claim of each identity that Varroa shows to the engine.
	// +optional
	// +kubebuilder:default=varroa
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Audience string `json:"audience,omitempty"`
	// Egress adds address ranges to the network rules to the engine.
	// +optional
	Egress SecretsEngineEgress `json:"egress,omitempty"`
	// OpenBao is the provider block for OpenBao and HashiCorp Vault.
	// +optional
	OpenBao *OpenBaoSpec `json:"openbao,omitempty"`
}

// SecretsEngineEgress holds the address ranges of the engine.
type SecretsEngineEgress struct {
	// CIDRs lists address ranges that the network rules allow on the port of the
	// address. An address <service>.<namespace>.svc needs no range, because the
	// operator allows the pods of that Service.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=43
	// +listType=set
	CIDRs []string `json:"cidrs,omitempty"`
}

// OpenBaoSpec is the provider block for OpenBao and HashiCorp Vault.
type OpenBaoSpec struct {
	// Address is the URL of the engine: https with a host, or http for
	// <service>.<namespace>.svc and <service>.<namespace>.svc.cluster.local.
	// It has no user part, no path, no query, and no fragment.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self.matches('^https://([A-Za-z0-9]([-A-Za-z0-9.]*[A-Za-z0-9])?|[[][0-9A-Fa-f:.]+[]])(:[0-9]{1,5})?/?$') || self.matches('^http://[a-z0-9]([-a-z0-9]*[a-z0-9])?[.][a-z0-9]([-a-z0-9]*[a-z0-9])?[.]svc([.]cluster[.]local)?(:[0-9]{1,5})?/?$')",message="address must be https with a host, or http for <service>.<namespace>.svc, with no user part, path, query, or fragment"
	Address string `json:"address"`
	// CABundle holds the PEM certificates that sign the certificate of the
	// engine. Empty trusts the system roots.
	// +optional
	// +kubebuilder:validation:MaxLength=65536
	CABundle string `json:"caBundle,omitempty"`
	// Namespace is the namespace of the engine that holds the mounts.
	// +optional
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`
	Namespace string `json:"namespace,omitempty"`
	// AuthMount is the path of the JWT auth method.
	// +optional
	// +kubebuilder:default=jwt
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`
	AuthMount string `json:"authMount,omitempty"`
	// KVMounts lists the only mounts that Varroa reads. An empty list refuses
	// each path.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +listType=map
	// +listMapKey=path
	KVMounts []KVMount `json:"kvMounts,omitempty"`
}

// KVMount is one key-value mount of the engine.
type KVMount struct {
	// Path is the path of the mount. The longest path that a reference starts
	// with wins.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`
	Path string `json:"path"`
	// Version is the version of the key-value engine at this mount.
	// +kubebuilder:validation:Enum=1;2
	Version int32 `json:"version"`
}

// SecretsEngineStatus is the observed state of the engine. Two writers patch
// it, so each field is absent when its writer does not send it.
type SecretsEngineStatus struct {
	// Identity holds what an administrator gives to the engine.
	// +optional
	Identity *SecretsEngineIdentity `json:"identity,omitempty"`
	// ObservedGeneration is the generation that the last check used.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// LastCheckTime is the time of the last check of the engine.
	// +optional
	LastCheckTime *metav1.Time `json:"lastCheckTime,omitempty"`
	// Conditions holds Ready and IdentityReady.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// SecretsEngineIdentity holds the issuer and the public keys of the identities.
type SecretsEngineIdentity struct {
	// Issuer is the iss claim of each identity.
	// +optional
	Issuer string `json:"issuer,omitempty"`
	// Keys lists the public keys.
	// +optional
	// +listType=map
	// +listMapKey=kid
	Keys []IdentityKey `json:"keys,omitempty"`
}

// IdentityKey is one public key.
type IdentityKey struct {
	// KID is the id of the key in the header of an identity.
	KID string `json:"kid"`
	// State is current, next, or previous.
	// +kubebuilder:validation:Enum=current;next;previous
	State string `json:"state"`
	// PublicKeyPEM is the public key in PEM form.
	PublicKeyPEM string `json:"publicKeyPEM"`
	// Since is the time when the key got this state.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true

// SecretsEngineList contains a list of SecretsEngine objects.
type SecretsEngineList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SecretsEngine `json:"items"`
}
