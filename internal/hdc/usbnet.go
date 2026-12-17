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

// USBProbeResult summarizes read-only Windows USB network adapters and physically connected smartphones.
type USBProbeResult struct {
	Adapters        []USBNetAdapter
	AppleUSB        bool
	PhoneUSB        bool
	PhoneName       string
	HasHDBOnly      bool
	HasADBInterface bool
	ADBHardwareSig  string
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

// ClassifyUSBPhoneNode checks whether a present USB PnP node is a real plugged-in smartphone interface
// (WPD/MTP portable device, ADB/HDC/HDB mobile interface) rather than PC peripherals like RGB controllers,
// mice, keyboards, hubs, or audio devices.
func ClassifyUSBPhoneNode(instanceID, devClass, friendly, desc string, compatIDs []string) (isPhone bool, name string, isHDB bool, isADB bool) {
	upperID := strings.ToUpper(strings.TrimSpace(instanceID))
	// Apple iOS devices are handled separately by ParseAppleUSBDevicePresent so they get iOS-specific guidance.
	if strings.Contains(upperID, "VID_05AC") {
		return false, "", false, false
	}

	cls := strings.ToUpper(strings.TrimSpace(devClass))
	for _, rawC := range compatIDs {
		c := strings.ToUpper(strings.TrimSpace(rawC))
		switch {
		case strings.Contains(c, "MS_COMP_MTP"):
			isPhone = true
		case strings.Contains(c, "CLASS_FF&SUBCLASS_42&PROT_01"): // ADB interface
			isPhone = true
			isADB = true
		case strings.Contains(c, "CLASS_FF&SUBCLASS_50&PROT_01"): // HDC interface
			isPhone = true
		case strings.Contains(c, "CLASS_FF&SUBCLASS_48&PROT_01"): // HDB interface
			isPhone = true
			isHDB = true
		}
	}

	if cls == "WPD" && strings.HasPrefix(upperID, "USB\\") {
		isPhone = true
	}

	combinedName := strings.ToLower(strings.TrimSpace(friendly + " " + desc))
	if strings.Contains(combinedName, "hdb interface") {
		isPhone = true
		isHDB = true
	}
	if strings.Contains(combinedName, "adb interface") {
		isPhone = true
		isADB = true
	}

	if !isPhone {
		return false, "", false, false
	}

	if friendly != "" && !isGenericUSBName(friendly) {
		name = strings.TrimSpace(friendly)
	} else if desc != "" && !isGenericUSBName(desc) {
		name = strings.TrimSpace(desc)
	}
	return true, name, isHDB, isADB
}

func isGenericUSBName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return true
	}
	generic := []string{
		"usb composite device",
		"usb 输入设备",
		"usb 大容量存储设备",
		"usb mass storage",
		"usb device",
		"generic usb",
		"winusb",
		"hdb interface",
		"adb interface",
		"hdc interface",
		"mtp usb device",
		"usb root hub",
	}
	for _, g := range generic {
		if strings.Contains(lower, g) {
			return true
		}
	}
	return false
}
