//go:build !unix

package uhttp

func setSmallSendBuf(uintptr) error { return nil }
