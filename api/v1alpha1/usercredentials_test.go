package v1alpha1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestNextPasswordChange(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 5, 700_000_000, time.UTC)
	at := func(sec int) *UserCredentials {
		lc := metav1.NewTime(time.Date(2026, 12, 13, 10, 0, sec, 0, time.UTC))
		return &UserCredentials{LastChanged: &lc}
	}
	for _, tc := range []struct {
		name string
		prev *UserCredentials
		want int64
	}{
		{"no earlier password", nil, now.Unix()},
		{"no earlier time", &UserCredentials{PasswordHash: "x"}, now.Unix()},
		{"earlier second", at(4), now.Unix()},
		{"same second", at(5), now.Unix() + 1},
		{"writer clock behind", at(9), now.Unix() + 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NextPasswordChange(tc.prev, now)
			if got.Unix() != tc.want {
				t.Errorf("NextPasswordChange = %d, want %d", got.Unix(), tc.want)
			}
			if got.Nanosecond() != 0 {
				t.Errorf("NextPasswordChange = %v, want whole seconds", got)
			}
		})
	}
}
