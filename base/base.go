package base

import "context"

// Init starts base background services bound to ctx.
func Init(ctx context.Context) {
	initTimeTaskRunner(ctx)
}

// Close stops base background services and waits for exit.
func Close() {
	stopTimeTaskRunner()
}
