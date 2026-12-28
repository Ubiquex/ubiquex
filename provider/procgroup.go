package provider

import "context"

type ownGroupKey struct{}

// InOwnProcessGroup makes Launch, called with the context it returns, start the
// provider in a process group of its own. A signal that is sent to the whole
// group of this process then does not reach the provider.
//
// It is for a caller that finishes what it has begun when it is told to stop,
// and closes its providers after that. MCP clients send SIGTERM to the group of
// the server they started, and a provider does not survive it (SIGINT it
// ignores). Without such a caller the provider would be left running, and so it
// is, idle, if the whole group of this process gets SIGKILL.
func InOwnProcessGroup(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownGroupKey{}, true)
}

func wantsOwnProcessGroup(ctx context.Context) bool {
	return ctx.Value(ownGroupKey{}) != nil
}
