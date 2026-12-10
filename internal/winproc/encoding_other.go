//go:build !windows

package winproc

func detectSystemCodePage() (acp uint32, oemcp uint32) {
	return 65001, 65001
}
