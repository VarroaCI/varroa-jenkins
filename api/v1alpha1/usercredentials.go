package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NextPasswordChange answers the status.credentials.lastChanged time of a new
// password hash that replaces prev. A local session carries the lastChanged
// time of the password that opened it, and the session check refuses a
// session whose time is earlier than the stored time.
//
// Every writer of a password hash calls it. The time is in whole seconds,
// because the API server stores whole seconds. It is at least one second
// after the time in prev, so a session of the replaced password always
// carries an earlier time, also when two changes fall in one second or the
// clock of the writer is behind the clock of the earlier writer.
func NextPasswordChange(prev *UserCredentials, now time.Time) metav1.Time {
	next := time.Unix(now.Unix(), 0)
	if prev != nil && prev.LastChanged != nil {
		if floor := time.Unix(prev.LastChanged.Unix()+1, 0); next.Before(floor) {
			next = floor
		}
	}
	return metav1.NewTime(next)
}
