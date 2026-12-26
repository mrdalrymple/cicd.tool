package config

// Defaults for how long the operational tables are kept, in days.
const (
	DefaultOperationalEventsDays = 90
	DefaultOperationalWorkerDays = 7
	DefaultOperationalQueueDays  = 30
)

// OperationalConfig sets how long small operational records are kept:
// control-repo update events, the health rows of workers that stopped
// checking in, and finished queue jobs with webhook delivery IDs.
type OperationalConfig struct {
	EventsDays Limit `yaml:"events_days,omitempty"`
	WorkerDays Limit `yaml:"worker_days,omitempty"`
	QueueDays  Limit `yaml:"queue_days,omitempty"`
}

// IsZero lets omitempty drop an empty section.
func (c OperationalConfig) IsZero() bool {
	return c.EventsDays.IsZero() && c.WorkerDays.IsZero() && c.QueueDays.IsZero()
}

// OperationalRetention is the effective retention in days; 0 means never.
type OperationalRetention struct {
	EventsDays, WorkerDays, QueueDays int
}

// Retention returns the settings with defaults applied.
func (c OperationalConfig) Retention() OperationalRetention {
	return OperationalRetention{
		EventsDays: c.EventsDays.resolve(DefaultOperationalEventsDays),
		WorkerDays: c.WorkerDays.resolve(DefaultOperationalWorkerDays),
		QueueDays:  c.QueueDays.resolve(DefaultOperationalQueueDays),
	}
}
