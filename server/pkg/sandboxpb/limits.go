package sandboxpb

const (
	MaxFileBytes    = 64 << 20
	MaxMessageBytes = MaxFileBytes + (1 << 20)
)
