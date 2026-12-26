package v1alpha1

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSecretsEngineDeepCopyIsIndependent(t *testing.T) {
	now := metav1.NewTime(time.Unix(1000, 0))
	build := func() *SecretsEngine {
		check, since := now, now
		return &SecretsEngine{
			ObjectMeta: metav1.ObjectMeta{Name: "main"},
			Spec: SecretsEngineSpec{
				Audience: "varroa",
				Egress:   SecretsEngineEgress{CIDRs: []string{"192.0.2.0/24"}},
				OpenBao: &OpenBaoSpec{
					Address:  "https://bao.example.org",
					KVMounts: []KVMount{{Path: "kv", Version: 2}},
				},
			},
			Status: SecretsEngineStatus{
				Identity: &SecretsEngineIdentity{
					Issuer: "https://varroa.example.org/api/v1/identity",
					Keys:   []IdentityKey{{KID: "k1", State: "current", PublicKeyPEM: "pem", Since: &since}},
				},
				LastCheckTime: &check,
				Conditions:    []metav1.Condition{{Type: SecretsEngineCondReady, Status: metav1.ConditionTrue}},
			},
		}
	}
	in := build()
	out := in.DeepCopy()
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("copy differs: %+v", out)
	}
	list := (&SecretsEngineList{Items: []SecretsEngine{*in}}).DeepCopy()
	for _, c := range []*SecretsEngine{out, &list.Items[0]} {
		c.Spec.Egress.CIDRs[0] = "changed"
		c.Spec.OpenBao.Address = "changed"
		c.Spec.OpenBao.KVMounts[0].Path = "changed"
		c.Status.Identity.Keys[0].KID = "changed"
		c.Status.Identity.Keys[0].Since.Time = time.Unix(1, 0)
		c.Status.LastCheckTime.Time = time.Unix(1, 0)
		c.Status.Conditions[0].Status = metav1.ConditionFalse
	}
	if !reflect.DeepEqual(in, build()) {
		t.Fatalf("a change of a copy reached the original: %+v", in)
	}
}

func TestTenantSecretsDeepCopyIsIndependent(t *testing.T) {
	build := func() *TenantPipelinesSpec {
		return &TenantPipelinesSpec{Secrets: &TenantSecretsSpec{Credentials: []EngineCredential{{
			ID: "deploy-key", Kind: EngineCredentialSecretText, Use: EngineCredentialUsePipeline,
			From:         EngineRef{Engine: "main", Role: "app", Path: "kv/app", Fields: map[string]string{"secret": "token"}},
			AllowedHosts: []string{"git.example.org"},
		}}}}
	}
	in := build()
	out := in.DeepCopy()
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("copy differs: %+v", out)
	}
	c := in.Secrets.Credentials[0]
	for _, changed := range []*EngineCredential{&out.Secrets.Credentials[0], &in.Secrets.DeepCopy().Credentials[0], c.DeepCopy()} {
		changed.ID = "changed"
		changed.AllowedHosts[0] = "changed"
		changed.From.Fields["secret"] = "changed"
	}
	c.From.DeepCopy().Fields["secret"] = "changed"
	if !reflect.DeepEqual(in, build()) {
		t.Fatalf("a change of a copy reached the original: %+v", in)
	}
}
