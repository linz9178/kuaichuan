package hdc

import (
	"net"
	"strings"
)

// USBNetAdapter describes an active point-to-point USB phone network interface
// such as Apple Mobile Device Ethernet (iPhone/iPad USB Hotspot) or Android RNDIS/NCM USB tethering.
type USBNetAdapter struct {
	ID          string
	Name        string
	Description string
	IPv4        string
	Kind        string // "ios_usb" or "usb_net"
}

var usbNetDenyTokens = []string{
	"wintun",
	"meta tunnel",
	"catbox",
	"clash",
	"mihomo",
	"sing-box",
	"tailscale",
	"wireguard",
	"radmin",
	"zerotier",
	"openvpn",
	"tap-windows",
	"hyper-v",
	"vethernet",
	"wsl",
	"vmware",
	"virtualbox",
	"loopback",
	"teredo",
	"isatap",
	"bluetooth",
	"wi-fi",
	"wifi",
	"wireless",
	"wlan",
	"802.11",
	"pcie",
	"pci\\ven_",
	"realtek pcie",
	"intel(r) ethernet",
	"killer e",
}

// ClassifyUSBNetAdapter determines whether a Windows network adapter is a USB phone Ethernet interface
// (iPhone/iPad Apple Mobile Device Ethernet, Android/HarmonyOS RNDIS or USB NCM/ECM) while strictly
// rejecting Wi-Fi, regular PCIe Ethernet, VPN, proxy (CatBox/Clash/Wintun), and Hyper-V/WSL virtual adapters.
func ClassifyUSBNetAdapter(friendlyName, description string) (string, bool) {
	combined := strings.ToLower(strings.TrimSpace(friendlyName + " " + description))
	if combined == "" {
		return "", false
	}
	for _, deny := range usbNetDenyTokens {
		if strings.Contains(combined, deny) {
			return "", false
		}
	}

	// Apple iPhone / iPad USB Ethernet (Personal Hotspot via USB / CDC-NCM).
	if strings.Contains(combined, "apple mobile device ethernet") ||
		strings.Contains(combined, "apple usb ethernet") ||
		strings.Contains(combined, "appleusbethernet") ||
		((strings.Contains(combined, "iphone") || strings.Contains(combined, "ipad")) &&
			(strings.Contains(combined, "usb") || strings.Contains(combined, "ethernet") || strings.Contains(combined, "ncm"))) {
		return "ios_usb", true
	}

	// Universal phone USB Tethering (RNDIS / CDC-NCM / CDC-ECM).
	if strings.Contains(combined, "remote ndis") ||
		strings.Contains(combined, "rndis") ||
		strings.Contains(combined, "usb ncm") ||
		strings.Contains(combined, "usbncm") ||
		strings.Contains(combined, "cdc ncm") ||
		strings.Contains(combined, "ncm host") ||
		strings.Contains(combined, "cdc ecm") ||
		strings.Contains(combined, "usb ecm") {
		return "usb_net", true
	}

	if strings.Contains(combined, "android") &&
		(strings.Contains(combined, "usb") || strings.Contains(combined, "ethernet") || strings.Contains(combined, "network")) {
		return "usb_net", true
	}

	return "", false
}

// IsValidUSBNetIPv4 verifies an address is a usable non-loopback, non-APIPA private IPv4 address.
func IsValidUSBNetIPv4(raw string) bool {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	return !v4.IsLoopback() && !v4.IsLinkLocalUnicast() && v4.IsPrivate()
}

// ParseAppleUSBDevicePresent checks Windows PnP USB instance IDs for a physically connected iPhone or iPad
// (Apple VID 0x05AC with iOS mobile PIDs 0x1290-0x12AF or 0x1901-0x1905).
func ParseAppleUSBDevicePresent(instanceIDs []string) bool {
	for _, raw := range instanceIDs {
		id := strings.ToUpper(strings.TrimSpace(raw))
		if !strings.Contains(id, "VID_05AC") {
			continue
		}
		idx := strings.Index(id, "PID_")
		if idx < 0 || idx+8 > len(id) {
			continue
		}
		pid := id[idx+4 : idx+8]
		if strings.HasPrefix(pid, "129") || strings.HasPrefix(pid, "12A") {
			return true
		}
		switch pid {
		case "1901", "1902", "1903", "1904", "1905":
			return true
		}
	}
	return false
}
