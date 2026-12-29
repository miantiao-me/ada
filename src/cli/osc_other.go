//go:build !unix

package cli

func (*programResume) watchContinue() func() { return func() {} }
