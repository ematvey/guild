package bus

const (
	NotifyPrefix               = "guild.notify."
	NotifyWildcard             = "guild.notify.>"
	TurnStopWildcard           = "guild.stop.>"
	MachinePresenceSubject     = "guild.machine.presence"
	MachinePresenceSyncSubject = "guild.machine.presence.sync"
)

// NotifySubject returns the Core NATS subject for a database/domain notification channel.
func NotifySubject(channel string) string {
	return NotifyPrefix + channel
}

// LiveSubject returns the Core NATS subject for live streaming events of a chat.
func LiveSubject(chatID string) string {
	return "guild.live." + chatID
}

// LiveSnapshotSubject returns the Core NATS request-reply subject for a chat's live snapshot.
func LiveSnapshotSubject(chatID string) string {
	return "guild.live." + chatID + ".snapshot"
}

// TurnStopSubject returns the Core NATS subject used to request cancellation of a running turn.
func TurnStopSubject(turnID string) string {
	return "guild.stop." + turnID
}

// ExternalHarnessSteerSubject returns the Core NATS request-reply subject used to
// deliver live steering to a running external harness turn for chatID across replicas.
func ExternalHarnessSteerSubject(chatID string) string {
	return "guild.steer." + chatID
}

// MachineDispatchSubject returns the Core NATS subject for dispatching work to a paired machine.
func MachineDispatchSubject(machineID string) string {
	return "guild.machine." + machineID + ".dispatch"
}

// MachineCancelSubject returns the Core NATS subject for canceling work on a paired machine.
func MachineCancelSubject(machineID string) string {
	return "guild.machine." + machineID + ".cancel"
}

// MachineRequestSubject returns the Core NATS request-reply subject for a paired machine.
func MachineRequestSubject(machineID string) string {
	return "guild.machine." + machineID + ".req"
}

// MachineHarnessOpenSubject returns the Core NATS request-reply subject for registering
// a remote harness event stream on the replica owning machineID's socket.
func MachineHarnessOpenSubject(machineID string) string {
	return "guild.machine." + machineID + ".harness.open"
}

// MachineHarnessCloseSubject returns the Core NATS subject for releasing a remote
// harness event stream on the replica owning machineID's socket.
func MachineHarnessCloseSubject(machineID string) string {
	return "guild.machine." + machineID + ".harness.close"
}

// MachineHarnessControlSubject returns the Core NATS request-reply subject for
// forwarding harness_control frames to the replica owning machineID's socket.
func MachineHarnessControlSubject(machineID string) string {
	return "guild.machine." + machineID + ".harness.control"
}

// MachineHarnessEventSubject returns the Core NATS subject carrying harness_event
// frames for requestID back to the replica that opened the stream.
func MachineHarnessEventSubject(requestID string) string {
	return "guild.machine.harness.event." + requestID
}

// MachineDisplaceSubject returns the Core NATS subject used to displace an older connection for a machine.
func MachineDisplaceSubject(machineID string) string {
	return "guild.machine." + machineID + ".displace"
}

// WSTicketClaimSubject returns the Core NATS request-reply subject used to atomically claim
// a single-use WebSocket upgrade ticket from its issuing replica.
func WSTicketClaimSubject(podID string) string {
	return "guild.ws.ticket.claim." + podID
}
