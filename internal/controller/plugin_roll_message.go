package controller

import "strings"

// PluginRollStartedMessage is the message of the Provisioning condition when a
// plugin change started the pod roll. Each other cause writes another message.
const PluginRollStartedMessage = "re-provisioning to install plugin-set change"

// RolloutGatesUnreadCause is the cause of a hold whose gate input failed to
// read. No status field records that hold.
const RolloutGatesUnreadCause = "held because the rollout gates cannot be read"

const (
	pluginLineSeparator  = ", "
	pluginCauseSeparator = " — "
)

// pluginInstallMessage writes the message of a True PluginInstallRequired
// condition: the changed plugin lines, and the cause of the wait when one exists.
func pluginInstallMessage(changes []string, cause string) string {
	message := strings.Join(changes, pluginLineSeparator)
	if cause != "" {
		message += pluginCauseSeparator + cause
	}
	return message
}

// ParsePluginInstallMessage reads the text that pluginInstallMessage writes.
func ParsePluginInstallMessage(message string) (changes []string, cause string) {
	lines, cause, _ := strings.Cut(message, pluginCauseSeparator)
	if lines == "" {
		return nil, cause
	}
	return strings.Split(lines, pluginLineSeparator), cause
}
