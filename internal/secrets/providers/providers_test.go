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

func TestForCellRefusesWhatOpenRefuses(t *testing.T) {
	good := v1alpha1.SecretsEngineSpec{Audience: "a", OpenBao: &v1alpha1.OpenBaoSpec{Address: "https://bao.example.org"}}
	if got, err := ForCell(good); err != nil || got.Audience != "a" || got.OpenBao == good.OpenBao || got.OpenBao.Address != good.OpenBao.Address {
		t.Errorf("a good spec: %+v, %v", got, err)
	}
	for name, spec := range map[string]v1alpha1.SecretsEngineSpec{
		"no block":   {Audience: "a"},
		"a user":     {OpenBao: &v1alpha1.OpenBaoSpec{Address: "https://u:p@bao.example.org"}},
		"bad bundle": {OpenBao: &v1alpha1.OpenBaoSpec{Address: "https://bao.example.org", CABundle: "x"}},
	} {
		if got, err := ForCell(spec); err == nil || got.OpenBao != nil || got.Audience != "" {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}
