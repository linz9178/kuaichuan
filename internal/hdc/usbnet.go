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

// ClassifyUSBNetAdapter checks whether a Windows network adapter description is a candidate USB phone
// Ethernet interface (iPhone/iPad Apple Mobile Device Ethernet, Android/HarmonyOS RNDIS or USB NCM/ECM)
// while rejecting Wi-Fi, PCIe Ethernet, VPN, proxy (CatBox/Clash/Wintun), and Hyper-V/WSL virtual adapters.
// On Windows, candidates are further hardware-verified via VerifyUSBNetAdapterPnP before binding listeners.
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

	// Only match positive allow tokens against the OS driver Description (not user-editable FriendlyName)
	// so renaming an ordinary LAN adapter to "iPhone USB" cannot bypass classification.
	descLower := strings.ToLower(strings.TrimSpace(description))
	if descLower == "" {
		return "", false
	}

	// Exclude Apple's wired USB Ethernet Adapter dongle (VID_05AC&PID_1402), which is not an iPhone/iPad.
	if strings.Contains(descLower, "apple usb ethernet adapter") {
		return "", false
	}

	// Apple iPhone / iPad USB Ethernet (Personal Hotspot via USB / CDC-NCM).
	if strings.Contains(descLower, "apple mobile device ethernet") ||
		strings.Contains(descLower, "appleusbethernet") ||
		((strings.Contains(descLower, "iphone") || strings.Contains(descLower, "ipad")) &&
			(strings.Contains(descLower, "usb") || strings.Contains(descLower, "ethernet") || strings.Contains(descLower, "ncm"))) {
		return "ios_usb", true
	}

	// Universal phone USB Tethering (RNDIS / CDC-NCM / CDC-ECM).
	if strings.Contains(descLower, "remote ndis") ||
		strings.Contains(descLower, "rndis") ||
		strings.Contains(descLower, "usb ncm") ||
		strings.Contains(descLower, "usbncm") ||
		strings.Contains(descLower, "cdc ncm") ||
		strings.Contains(descLower, "ncm host") ||
		strings.Contains(descLower, "cdc ecm") ||
		strings.Contains(descLower, "usb ecm") {
		return "usb_net", true
	}

	if strings.Contains(descLower, "android") &&
		(strings.Contains(descLower, "usb") || strings.Contains(descLower, "ethernet") || strings.Contains(descLower, "network")) {
		return "usb_net", true
	}

	return "", false
}

// wiredUSBNetChipVIDs are USB Vendor IDs belonging to standalone wired USB Ethernet dongles / Type-C docks
// (frequently exposed on Windows 10/11 as "USB NCM Host Device") that must never be mistaken for smartphones.
var wiredUSBNetChipVIDs = map[string]bool{
	"0BDA": true, // Realtek (RTL8152/8153/8156 USB Ethernet)
	"0B95": true, // ASIX (AX88179/AX88179A/AX88772 USB Ethernet)
	"0424": true, // Microchip / SMSC (LAN7500/LAN7800/LAN9514)
	"17E9": true, // DisplayLink docking stations
	"2357": true, // TP-Link USB Ethernet
	"2001": true, // D-Link USB Ethernet
	"050D": true, // Belkin USB Ethernet
	"13B1": true, // Linksys USB Ethernet
	"413C": true, // Dell Docks / Ethernet
	"03F0": true, // HP Docks / Ethernet
	"8086": true, // Intel Ethernet
	"0A5C": true, // Broadcom
	"2ECA": true, // Marvell / Aquantia
}

// knownPhoneUSBVendorVIDs are USB Vendor IDs dedicated to smartphones / mobile chipsets whose
// RNDIS/NCM interfaces represent phone USB tethering rather than wired LAN docks.
var knownPhoneUSBVendorVIDs = map[string]bool{
	"18D1": true, // Google / Android
	"12D1": true, // Huawei
	"339B": true, // Honor
	"04E8": true, // Samsung Mobile
	"2717": true, // Xiaomi / Redmi / POCO
	"22D9": true, // OPPO / Realme / OnePlus
	"2A70": true, // OnePlus
	"2D95": true, // vivo / iQOO
	"0FCE": true, // Sony Mobile
	"22B8": true, // Motorola
	"19D2": true, // ZTE / Nubia
	"2A45": true, // Meizu
	"2B0E": true, // Nothing
	"0BB4": true, // HTC
	"05C6": true, // Qualcomm mobile
	"0E8D": true, // MediaTek mobile
	"1782": true, // Unisoc / Spreadtrum
	"1004": true, // LG Mobile
	"2C7C": true, // Quectel / mobile modem
}

// extractUSBVIDPID parses 4-hex-digit VID and PID from a Windows USB PnP instance ID (e.g. USB\VID_05AC&PID_12A8\...).
func extractUSBVIDPID(pnpInstanceID string) (vid, pid string, ok bool) {
	upper := strings.ToUpper(strings.TrimSpace(pnpInstanceID))
	if !strings.HasPrefix(upper, "USB\\") {
		return "", "", false
	}
	vIdx := strings.Index(upper, "VID_")
	if vIdx < 0 || vIdx+8 > len(upper) {
		return "", "", false
	}
	vid = upper[vIdx+4 : vIdx+8]
	pIdx := strings.Index(upper, "PID_")
	if pIdx >= 0 && pIdx+8 <= len(upper) {
		pid = upper[pIdx+4 : pIdx+8]
	}
	return vid, pid, true
}

func isAppleMobilePID(pid string) bool {
	pid = strings.ToUpper(strings.TrimSpace(pid))
	if strings.HasPrefix(pid, "129") || strings.HasPrefix(pid, "12A") {
		return true
	}
	switch pid {
	case "1901", "1902", "1903", "1904", "1905":
		return true
	}
	return false
}

// VerifyUSBNetAdapterPnP confirms via Windows PnP hardware identity that a candidate network adapter
// is genuinely a tethered smartphone rather than a USB-C dock, wired USB Ethernet dongle, or virtual NIC.
func VerifyUSBNetAdapterPnP(candidateKind, pnpInstanceID string, hasPhoneSibling bool) (string, bool) {
	vid, pid, ok := extractUSBVIDPID(pnpInstanceID)
	if !ok {
		return "", false
	}
	// Apple hardware: strictly require iPhone/iPad mobile PIDs; reject Apple USB Ethernet Adapter (PID_1402) etc.
	if vid == "05AC" {
		if isAppleMobilePID(pid) {
			return "ios_usb", true
		}
		return "", false
	}
	if candidateKind == "ios_usb" {
		return "", false
	}
	// Reject known wired USB Ethernet dongle / Type-C docking station chipsets.
	if wiredUSBNetChipVIDs[vid] {
		return "", false
	}
	// Positive smartphone confirmation: either a sibling PnP smartphone interface (MTP/ADB/HDC/HDB)
	// on the same USB device or a recognized mobile vendor VID.
	if hasPhoneSibling || knownPhoneUSBVendorVIDs[vid] {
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
		vid, pid, ok := extractUSBVIDPID(raw)
		if ok && vid == "05AC" && isAppleMobilePID(pid) {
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
