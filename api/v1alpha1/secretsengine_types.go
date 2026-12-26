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

// EngineRef names fields of one secret in the secrets engine. It holds no value.
type EngineRef struct {
	// Engine is the name of the SecretsEngine object.
	// +optional
	// +kubebuilder:default=main
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Engine string `json:"engine,omitempty"`
	// Role is the role of the engine that the read signs in with.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Role string `json:"role"`
	// Path is the path of the secret, with its mount. The rule is the syntax of the
	// provider, which refuses each other path at the read.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule=`self.matches(r'^([^/.?#%\p{Cc}]|\.[^/.?#%\p{Cc}]|\.\.[^/?#%\p{Cc}])[^/?#%\p{Cc}]*(/([^/.?#%\p{Cc}]|\.[^/.?#%\p{Cc}]|\.\.[^/?#%\p{Cc}])[^/?#%\p{Cc}]*)*$')`,message="a path has no empty segment, no segment . or .., no control character, and none of ? # %"
	Path string `json:"path"`
	// Fields maps a field of the credential to the field of the secret that
	// holds it.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=4
	// +kubebuilder:validation:XValidation:rule="self.all(f, size(self[f]) >= 1 && size(self[f]) <= 255)",message="each field of the secret needs a name of 1 to 255 characters"
	Fields map[string]string `json:"fields"`
}

// The kinds of an EngineCredential.
const (
	EngineCredentialUsernamePassword = "usernamePassword"
	EngineCredentialSecretText       = "secretText"
	EngineCredentialSSHPrivateKey    = "sshPrivateKey"
	EngineCredentialSecretFile       = "secretFile"
	EngineCredentialCertificate      = "certificate"
	EngineCredentialGitHubApp        = "githubApp"
)

// The uses of an EngineCredential.
const (
	// EngineCredentialUsePipeline makes a Jenkins credential of the declaration.
	EngineCredentialUsePipeline = "pipeline"
	// EngineCredentialUseAgentTask is for agent tasks alone. No build sees it.
	EngineCredentialUseAgentTask = "agentTask"
)

// EngineCredentialEncodingBase64 is the encoding of a secret whose main field
// holds Base64 text.
const EngineCredentialEncodingBase64 = "base64"

// TenantSecretsSpec holds what a pipelines tenant reads from the secrets engine.
type TenantSecretsSpec struct {
	// Credentials maps credential ids to references of the secrets engine.
	// +optional
	// +listType=map
	// +listMapKey=id
	// +kubebuilder:validation:MaxItems=64
	Credentials []EngineCredential `json:"credentials,omitempty"`
}

// EngineCredential is one declaration: a credential id and its reference. It
// grants nothing, because the engine decides each read.
// +kubebuilder:validation:XValidation:rule="self.from.fields.all(f, f in {'usernamePassword': ['username', 'password'], 'secretText': ['secret'], 'sshPrivateKey': ['username', 'privateKey', 'passphrase'], 'secretFile': ['file'], 'certificate': ['keystore', 'password'], 'githubApp': ['appID', 'privateKey', 'owner', 'apiUri']}[self.kind]) && (!has(self.filename) || self.kind == 'secretFile')",message="a field does not fit the kind. usernamePassword: username, password. secretText: secret. sshPrivateKey: username, privateKey, passphrase. secretFile: file. certificate: keystore, password. githubApp: appID, privateKey, owner, apiUri. filename is for secretFile only"
// +kubebuilder:validation:XValidation:rule="{'usernamePassword': ['password'], 'secretText': ['secret'], 'sshPrivateKey': ['privateKey'], 'secretFile': ['file'], 'certificate': ['keystore'], 'githubApp': ['appID', 'privateKey']}[self.kind].all(f, f in self.from.fields)",message="from.fields needs password for usernamePassword, secret for secretText, privateKey for sshPrivateKey, file for secretFile, keystore for certificate, and appID and privateKey for githubApp"
// +kubebuilder:validation:XValidation:rule="self.kind in ['usernamePassword', 'sshPrivateKey'] ? has(self.username) != ('username' in self.from.fields) : !has(self.username)",message="usernamePassword and sshPrivateKey need exactly one of username and from.fields.username, and no other kind has a username"
// +kubebuilder:validation:XValidation:rule="self.kind != 'certificate' || (has(self.encoding) && self.encoding == 'base64')",message="certificate needs the encoding base64"
type EngineCredential struct {
	// ID is the id that a credentialsId names.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]{1,128}$`
	ID string `json:"id"`
	// Kind is the kind of the credential.
	// +kubebuilder:validation:Enum=usernamePassword;secretText;sshPrivateKey;secretFile;certificate;githubApp
	Kind string `json:"kind"`
	// Use says who reads the credential: the pipelines or the agent tasks of the
	// tenant.
	// +optional
	// +kubebuilder:default=pipeline
	// +kubebuilder:validation:Enum=pipeline;agentTask
	Use string `json:"use,omitempty"`
	// From is the reference to the secret.
	From EngineRef `json:"from"`
	// Username is a literal username, in place of from.fields.username.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	Username string `json:"username,omitempty"`
	// Encoding is the form of the main field in the engine: password, secret,
	// privateKey, file, or keystore. The other fields are always text.
	// +optional
	// +kubebuilder:default=text
	// +kubebuilder:validation:Enum=text;base64
	Encoding string `json:"encoding,omitempty"`
	// Description is the text that Jenkins shows for the credential.
	// +optional
	// +kubebuilder:validation:MaxLength=255
	Description string `json:"description,omitempty"`
	// Filename is the name of the file of a secretFile. The default is the id.
	// +optional
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]*[A-Za-z0-9_-][A-Za-z0-9._-]*$`
	Filename string `json:"filename,omitempty"`
	// AllowedHosts lists the hosts that can get the credential. A library, a scan,
	// a Jenkinsfile, a commit status, a poll, and an agent task need a host of the
	// list.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	AllowedHosts []string `json:"allowedHosts,omitempty"`
}
