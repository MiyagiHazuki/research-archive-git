//go:build !linux || !cgo

package worktree

import (
	"context"
	"fmt"

	"rag.local/nas/pkg/objectfmt"
)

var errCheckout = fmt.Errorf("%w: checkout requires Linux with cgo", ErrUnsafe)

func Preflight(string, bool) error                         { return errCheckout }
func CheckSpace(string, string, int64, int64, int64) error { return errCheckout }
func NewCheckout(string, string, bool) (*Checkout, error)  { return nil, errCheckout }
func (*Checkout) Put(context.Context, string, objectfmt.Object, func(objectfmt.BlockRef) ([]byte, error)) error {
	return errCheckout
}
func (*Checkout) Validate(string, string) error                    { return errCheckout }
func (*Checkout) Publish(string, string, func(string) error) error { return errCheckout }
func (*Checkout) Cleanup(string, string, func(string) error) error { return errCheckout }
func (*Checkout) Discard(string, string) error                     { return errCheckout }
