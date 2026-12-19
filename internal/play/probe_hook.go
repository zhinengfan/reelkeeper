//go:build playhook

package play

import "context"

type probeHookKey struct{}

func probeSendHook(ctx context.Context, id int) {
	if hook, ok := ctx.Value(probeHookKey{}).(func(int)); ok {
		hook(id)
	}
}
