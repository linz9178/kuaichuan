//go:build !windows

package desktop

func IsSendToInstalled() bool          { return false }
func SetSendToEnabled(_ bool) error    { return nil }
func IsAutoStartEnabled() bool         { return false }
func SetAutoStartEnabled(_ bool) error { return nil }
func SendToast(_, _ string, _ func())  {}
