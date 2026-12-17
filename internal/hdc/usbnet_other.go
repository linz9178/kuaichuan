//go:build !windows

package hdc

// DetectUSBNetState returns empty USB-Net adapter state on non-Windows platforms.
func DetectUSBNetState() USBProbeResult {
	return USBProbeResult{}
}
