// Package providers selects the package of one engine product. It holds the only
// switch on the provider block.
package providers

import (
	"errors"

	"github.com/varroaci/varroa-jenkins/api/v1alpha1"
	"github.com/varroaci/varroa-jenkins/internal/secrets"
	"github.com/varroaci/varroa-jenkins/internal/secrets/openbao"
)

// Open returns the provider of the block that spec holds. The error names the
// setting that is wrong.
func Open(spec v1alpha1.SecretsEngineSpec) (secrets.Provider, error) {
	switch {
	case spec.OpenBao != nil:
		p, err := openbao.New(*spec.OpenBao)
		if err != nil {
			return nil, err
		}
		return p, nil
	default:
		return nil, errors.New("the object has no provider block")
	}
}

// ForCell returns the spec that may leave the operator. Its CA bundle holds
// certificates only. The error is the one of Open: settings that no connection can
// use do not leave the operator.
func ForCell(spec v1alpha1.SecretsEngineSpec) (v1alpha1.SecretsEngineSpec, error) {
	if _, err := Open(spec); err != nil {
		return v1alpha1.SecretsEngineSpec{}, err
	}
	out := *spec.DeepCopy()
	if out.OpenBao.CABundle != "" {
		certificates, err := openbao.Certificates(out.OpenBao.CABundle)
		if err != nil {
			return v1alpha1.SecretsEngineSpec{}, err
		}
		out.OpenBao.CABundle = certificates
	}
	return out, nil
}

// Address returns the URL of the engine, or "" with no provider block.
func Address(spec v1alpha1.SecretsEngineSpec) string {
	if spec.OpenBao != nil {
		return spec.OpenBao.Address
	}
	return ""
}
