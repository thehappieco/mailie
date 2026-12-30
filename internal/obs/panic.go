package obs

import (
	"fmt"
	"log/slog"
	"runtime/debug"
)

// Panicked says, at error, that a panic ended what msg names: the type of the
// value p that recover returned, and the stack. Never the value's own text: a
// library may panic with the words of whoever is at the other end of a
// connection, and those stay out of the log. It is called by the deferred
// function that recovered, whose stack still holds the frames that panicked.
func Panicked(log *slog.Logger, msg string, p any, args ...any) {
	log.Error(msg, append(args, "panic_type", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))...)
}
