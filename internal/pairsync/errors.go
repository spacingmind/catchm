package pairsync

import (
	"context"
	"errors"
)

// What can go wrong, in terms the UI can explain.
var (
	ErrBadCode      = errors.New("that isn't a pairing code")
	ErrNoHost       = errors.New("no computer is showing this code")
	ErrCodeInUse    = errors.New("this code is already in use")
	ErrWrongCode    = errors.New("the codes don't match")
	ErrExpired      = errors.New("the code expired")
	ErrRateLimited  = errors.New("too many attempts")
	ErrOffline      = errors.New("can't reach the pairing server")
	ErrUnavailable  = errors.New("the pairing server doesn't support pairing")
	ErrPeerLeft     = errors.New("the other computer disconnected")
	ErrPeerCanceled = errors.New("canceled on the other computer")
	ErrPeerFailed   = errors.New("the other computer had a problem")
	ErrPeerNoSpace  = errors.New("the other computer doesn't have enough free space")
	ErrNoSpace      = errors.New("not enough free space on this computer")
	ErrVersion      = errors.New("the two computers have different versions of CatchM")
	ErrLimit        = errors.New("the pairing server's size limit was reached")
	errRoomTaken    = errors.New("room taken")
	errProtocol     = errors.New("unexpected message from the other computer")
)

// Wire codes for {"t":"error"}.
const (
	codeCanceled = "canceled"
	codeNoSpace  = "no_space"
	codeVersion  = "version"
	codeFailed   = "failed"
)

func wireCode(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return codeCanceled
	case errors.Is(err, ErrNoSpace):
		return codeNoSpace
	case errors.Is(err, ErrVersion):
		return codeVersion
	}
	return codeFailed
}

func fromWire(code string) error {
	switch code {
	case codeCanceled:
		return ErrPeerCanceled
	case codeNoSpace:
		return ErrPeerNoSpace
	case codeVersion:
		return ErrVersion
	}
	return ErrPeerFailed
}

// Reason names an error for the UI, which explains it in the user's
// language.
func Reason(err error) string {
	for code, e := range map[string]error{
		"bad_code": ErrBadCode, "no_host": ErrNoHost, "code_in_use": ErrCodeInUse,
		"wrong_code": ErrWrongCode, "expired": ErrExpired, "rate_limited": ErrRateLimited,
		"offline": ErrOffline, "unavailable": ErrUnavailable, "peer_left": ErrPeerLeft,
		"peer_canceled": ErrPeerCanceled, "peer_no_space": ErrPeerNoSpace,
		"no_space": ErrNoSpace, "version": ErrVersion, "limit": ErrLimit,
	} {
		if errors.Is(err, e) {
			return code
		}
	}
	return "failed"
}
