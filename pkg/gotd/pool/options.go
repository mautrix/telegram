package pool

import "go.uber.org/zap"

// DCOptions is a Telegram data center connections pool options.
type DCOptions struct {
	// Logger is instance of zap.Logger. No logs by default.
	Logger *zap.Logger
	// MTProto options for connections.
	// Opened connection limit to the DC.
	MaxOpenConnections int64
	// DialBackoff delays creating connections after ones that failed before becoming ready.
	// It may be shared between DCs with the same ID.
	DialBackoff *DialBackoff
}

func (d *DCOptions) setDefaults() {
	if d.Logger == nil {
		d.Logger = zap.NewNop()
	}
	// It's okay to use zero value for MaxOpenConnections.
	if d.DialBackoff == nil {
		d.DialBackoff = NewDialBackoff(nil)
	}
}
