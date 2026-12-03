//go:build !unix

package codex

func isPlatformDefiniteClaimMkdirPreSendError(error) bool {
	return false
}
