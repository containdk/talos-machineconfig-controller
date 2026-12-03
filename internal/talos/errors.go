package talos

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/cosi-project/runtime/pkg/state"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// APIError is a request the node answered with an error. Its message keeps
// the first line only, with quoted spans removed, because Talos parse and
// validation errors can quote configuration values.
type APIError struct {
	Node    string
	Op      string
	Code    codes.Code
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("node %s: %s: %s: %s", e.Node, e.Op, e.Code, e.Message)
}

// GRPCStatus keeps status.Code working on the wrapped error.
func (e *APIError) GRPCStatus() *status.Status {
	return status.New(e.Code, e.Message)
}

// upgradeError is an installer that exited non-zero. last is its last
// progress line, which names an image or a step, never configuration.
type upgradeError struct {
	code int32
	last string
}

func (e *upgradeError) Error() string {
	if e.last == "" {
		return fmt.Sprintf("installer exited with code %d", e.code)
	}

	return fmt.Sprintf("installer exited with code %d; last progress: %s", e.code, e.last)
}

func (e *upgradeError) Unwrap() error { return ErrUpgradeFailed }

func wrapError(node, op string, err error) error {
	if err == nil {
		return nil
	}

	if ue, ok := errors.AsType[*upgradeError](err); ok {
		return fmt.Errorf("node %s: %s: %w", node, op, ue)
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, ErrNotPersisted) {
		return fmt.Errorf("node %s: %s: %w", node, op, err)
	}

	if isUnreachable(err) {
		return fmt.Errorf("node %s: %s: %w: %w", node, op, ErrUnreachable, err)
	}

	if st, ok := status.FromError(err); ok {
		return &APIError{Node: node, Op: op, Code: st.Code(), Message: sanitize(st.Message())}
	}

	return fmt.Errorf("node %s: %s: %s", node, op, sanitize(err.Error()))
}

// wrapApplyError is wrapError for an apply, where Talos answers
// InvalidArgument when it cannot parse or validate the configuration. Only
// an apply gets ErrRejected: the same code from another call is not a
// verdict on the configuration.
func wrapApplyError(node, op string, err error) error {
	err = wrapError(node, op, err)
	if err == nil {
		return nil
	}

	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Code == codes.InvalidArgument {
		return fmt.Errorf("%w: %w", ErrRejected, err)
	}

	return err
}

// notPersisted maps a COSI not-found to ErrNotPersisted. Talos creates the
// persistent MachineConfig on a no-reboot or staged apply, and not when a
// node boots with its STATE partition as the only source.
func notPersisted(err error) error {
	if state.IsNotFoundError(err) {
		return ErrNotPersisted
	}

	return err
}

func isUnreachable(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unavailable:
			// A failed TLS handshake surfaces as Unavailable, but it is a
			// credentials problem on a node that does answer.
			return !strings.Contains(st.Message(), "authentication handshake failed")
		case codes.DeadlineExceeded:
			return true
		default:
			return false
		}
	}

	var netErr net.Error

	return errors.As(err, &netErr)
}

// sanitize keeps the first line and drops text between double quotes or backticks.
func sanitize(msg string) string {
	msg = firstLine(msg)

	var b strings.Builder

	var quote rune

	for _, r := range msg {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0

				b.WriteRune(r)
			}
		case r == '"' || r == '`':
			quote = r

			b.WriteRune(r)
			b.WriteString("...")
		default:
			b.WriteRune(r)
		}
	}

	if quote != 0 {
		b.WriteRune(quote)
	}

	return b.String()
}
