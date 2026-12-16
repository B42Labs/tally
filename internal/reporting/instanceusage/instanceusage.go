// Package instanceusage reports the OpenStack instances that reserve more than
// they use. Package measure, below it, stores what each instance consumed as
// one row per instance and day. This package loads the MetricsQL expressions
// the measurement runs, and it is the one place that knows the platform, the
// resource type and the two states the report is built on.
package instanceusage

// The platform, the resource type and the two states the report is about. An
// instance consumes while it is active and nothing while it is shut off, and no
// other state makes it a candidate of the report.
const (
	Platform     = "openstack"
	ResourceType = "instance"
	ActiveState  = "active"
	ShutoffState = "shutoff"
)
