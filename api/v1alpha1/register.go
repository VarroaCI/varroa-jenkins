package v1alpha1

import "k8s.io/apimachinery/pkg/runtime/schema"

// CRD kind constants.
const (
	ControllerKind            = "Controller"
	VarroaRoleKind            = "VarroaRole"
	VarroaRoleBindingKind     = "VarroaRoleBinding"
	JenkinsRoleKind           = "JenkinsRole"
	JenkinsRoleBindingKind    = "JenkinsRoleBinding"
	UserKind                  = "User"
	GroupKind                 = "Group"
	PodTemplateKind           = "PodTemplate"
	CatalogSourceKind         = "CatalogSource"
	CatalogItemKind           = "CatalogItem"
	ComposedBundleKind        = "ComposedBundle"
	ProvisioningDefaultsKind  = "ProvisioningDefaults"
	JenkinsVersionProfileKind = "JenkinsVersionProfile"
	UpdateCenterKind          = "UpdateCenter"
	ControllerClassKind       = "ControllerClass"
	TenantKind                = "Tenant"
	CellPoolKind              = "CellPool"
	AssistantConfigKind       = "AssistantConfig"
	SecretsEngineKind         = "SecretsEngine"
)

// GroupVersionKind instances for each CRD kind.
var (
	ControllerGVK            = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: ControllerKind}
	VarroaRoleGVK            = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: VarroaRoleKind}
	VarroaRoleBindingGVK     = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: VarroaRoleBindingKind}
	JenkinsRoleGVK           = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: JenkinsRoleKind}
	JenkinsRoleBindingGVK    = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: JenkinsRoleBindingKind}
	UserGVK                  = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: UserKind}
	GroupGVK                 = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: GroupKind}
	PodTemplateGVK           = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: PodTemplateKind}
	CatalogSourceGVK         = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: CatalogSourceKind}
	CatalogItemGVK           = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: CatalogItemKind}
	ComposedBundleGVK        = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: ComposedBundleKind}
	ProvisioningDefaultsGVK  = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: ProvisioningDefaultsKind}
	JenkinsVersionProfileGVK = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: JenkinsVersionProfileKind}
	UpdateCenterGVK          = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: UpdateCenterKind}
	ControllerClassGVK       = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: ControllerClassKind}
	TenantGVK                = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: TenantKind}
	CellPoolGVK              = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: CellPoolKind}
	AssistantConfigGVK       = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: AssistantConfigKind}
	SecretsEngineGVK         = schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: SecretsEngineKind}
)
