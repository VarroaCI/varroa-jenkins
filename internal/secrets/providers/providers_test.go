package providers

import (
	"testing"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
)

func TestOpen(t *testing.T) {
	good := v1alpha1.SecretsEngineSpec{OpenBao: &v1alpha1.OpenBaoSpec{Address: "https://bao.example.org"}}
	if p, err := Open(good); err != nil || p == nil {
		t.Errorf("a good block: %v, %v", p, err)
	}
	if got := Address(good); got != "https://bao.example.org" {
		t.Errorf("the address is %q", got)
	}
	bad := v1alpha1.SecretsEngineSpec{OpenBao: &v1alpha1.OpenBaoSpec{Address: "https://[:]"}}
	if p, err := Open(bad); err == nil || p != nil {
		t.Errorf("a bad address: %v, %v", p, err)
	}
	if p, err := Open(v1alpha1.SecretsEngineSpec{}); err == nil || p != nil {
		t.Errorf("no block: %v, %v", p, err)
	}
	if got := Address(v1alpha1.SecretsEngineSpec{}); got != "" {
		t.Errorf("the address of no block is %q", got)
	}
}
