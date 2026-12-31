package transform

import "errors"

var (
	ErrBadEnforcementAction = errors.New("invalid enforcement action")
	ErrBadMatchScope        = errors.New("invalid match scope")
	ErrBadMatchKinds        = errors.New("invalid match kinds")
	ErrOperationMismatch    = errors.New("operations mismatch between webhook and constraint template")
	ErrOperationNoMatch     = errors.New("no matching operations between webhook and constraint template")
)
