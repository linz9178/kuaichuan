//go:build windows

package hdc

import (
	"fmt"
	"sort"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cmGetIDListFilterEnumerator = 0x00000001
	cmGetIDListFilterPresent    = 0x00000100
	cmLocateDevNodeNormal       = 0x00000000
	cmDRPDeviceDesc             = 0x00000001
	cmDRPCompatibleIDs          = 0x00000003
	cmDRPClass                  = 0x00000008
	cmDRPFriendlyName           = 0x0000000D
)

var (
	cfgmgr32DLL                   = syscall.NewLazyDLL("cfgmgr32.dll")
	procCMGetDeviceIDSizeW        = cfgmgr32DLL.NewProc("CM_Get_Device_ID_List_SizeW")
	procCMGetDeviceIDListW        = cfgmgr32DLL.NewProc("CM_Get_Device_ID_ListW")
	procCMLocateDevNodeW          = cfgmgr32DLL.NewProc("CM_Locate_DevNodeW")
	procCMGetDevNodeRegistryPropW = cfgmgr32DLL.NewProc("CM_Get_DevNode_Registry_PropertyW")
)

// DetectUSBNetState inspects local Windows adapters and present USB devices in read-only mode
// without spawning subprocesses or modifying any network/proxy settings.
func DetectUSBNetState() USBProbeResult {
	res := USBProbeResult{
		Adapters: detectUSBNetAdaptersWindows(),
	}
	ids := listPresentUSBDeviceIDsWindows()
	res.AppleUSB = ParseAppleUSBDevicePresent(ids)
	for _, ad := range res.Adapters {
		if ad.Kind == "ios_usb" {
			res.AppleUSB = true
			break
		}
	}

	var adbIDs []string
	for _, id := range ids {
		devInst := locateDevNode(id)
		if devInst == 0 {
			continue
		}
		devClass := readDevNodeString(devInst, cmDRPClass)
		friendly := readDevNodeString(devInst, cmDRPFriendlyName)
		desc := readDevNodeString(devInst, cmDRPDeviceDesc)
		compat := readDevNodeMultiString(devInst, cmDRPCompatibleIDs)

		isPhone, name, isHDB, isADB := ClassifyUSBPhoneNode(id, devClass, friendly, desc, compat)
		if !isPhone {
			continue
		}
		res.PhoneUSB = true
		if isHDB {
			res.HasHDBOnly = true
		}
		if isADB {
			res.HasADBInterface = true
			adbIDs = append(adbIDs, strings.ToUpper(strings.TrimSpace(id)))
		}
		if res.PhoneName == "" && name != "" {
			res.PhoneName = name
		}
	}
	if len(adbIDs) > 0 {
		sort.Strings(adbIDs)
		res.ADBHardwareSig = strings.Join(adbIDs, "|")
	}
	return res
}

func detectUSBNetAdaptersWindows() []USBNetAdapter {
	size := uint32(16384)
	var buf []byte
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		buf = make([]byte, size)
		err = windows.GetAdaptersAddresses(
			windows.AF_INET,
			windows.GAA_FLAG_INCLUDE_PREFIX,
			0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])),
			&size,
		)
		if err == nil {
			break
		}
		if err != windows.ERROR_BUFFER_OVERFLOW {
			return nil
		}
	}
	if err != nil || len(buf) == 0 {
		return nil
	}

	var result []USBNetAdapter
	seenIP := make(map[string]bool)
	for aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); aa != nil; aa = aa.Next {
		if aa.OperStatus != windows.IfOperStatusUp {
			continue
		}
		friendly := windows.UTF16PtrToString(aa.FriendlyName)
		desc := windows.UTF16PtrToString(aa.Description)
		kind, ok := ClassifyUSBNetAdapter(friendly, desc)
		if !ok {
			continue
		}

		for ua := aa.FirstUnicastAddress; ua != nil; ua = ua.Next {
			ip := ua.Address.IP()
			if ip == nil {
				continue
			}
			v4 := ip.To4()
			if v4 == nil {
				continue
			}
			ipStr := v4.String()
			if !IsValidUSBNetIPv4(ipStr) || seenIP[ipStr] {
				continue
			}
			seenIP[ipStr] = true
			name := strings.TrimSpace(desc)
			if name == "" {
				name = strings.TrimSpace(friendly)
			}
			result = append(result, USBNetAdapter{
				ID:          fmt.Sprintf("usbnet-%d-%s", aa.IfIndex, ipStr),
				Name:        friendly,
				Description: name,
				IPv4:        ipStr,
				Kind:        kind,
			})
			break
		}
	}
	return result
}

func listPresentUSBDeviceIDsWindows() []string {
	if procCMGetDeviceIDSizeW.Find() != nil || procCMGetDeviceIDListW.Find() != nil {
		return nil
	}
	filter, err := syscall.UTF16PtrFromString("USB")
	if err != nil {
		return nil
	}
	flags := uintptr(cmGetIDListFilterEnumerator | cmGetIDListFilterPresent)

	for attempt := 0; attempt < 2; attempt++ {
		var charLen uint32
		ret, _, _ := procCMGetDeviceIDSizeW.Call(
			uintptr(unsafe.Pointer(&charLen)),
			uintptr(unsafe.Pointer(filter)),
			flags,
		)
		if ret != 0 || charLen <= 1 {
			return nil
		}
		allocLen := charLen + 256
		buf := make([]uint16, allocLen)
		ret, _, _ = procCMGetDeviceIDListW.Call(
			uintptr(unsafe.Pointer(filter)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(allocLen),
			flags,
		)
		if ret == 0 {
			return splitMultiUTF16(buf)
		}
	}
	return nil
}

func locateDevNode(instanceID string) uint32 {
	if procCMLocateDevNodeW.Find() != nil || procCMGetDevNodeRegistryPropW.Find() != nil {
		return 0
	}
	idPtr, err := syscall.UTF16PtrFromString(instanceID)
	if err != nil {
		return 0
	}
	var devInst uint32
	ret, _, _ := procCMLocateDevNodeW.Call(
		uintptr(unsafe.Pointer(&devInst)),
		uintptr(unsafe.Pointer(idPtr)),
		cmLocateDevNodeNormal,
	)
	if ret != 0 {
		return 0
	}
	return devInst
}

func readDevNodeString(devInst, prop uint32) string {
	var regType uint32
	buf := make([]uint16, 256)
	bufBytes := uint32(len(buf) * 2)
	ret, _, _ := procCMGetDevNodeRegistryPropW.Call(
		uintptr(devInst),
		uintptr(prop),
		uintptr(unsafe.Pointer(&regType)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bufBytes)),
		0,
	)
	if ret != 0 || bufBytes < 2 {
		return ""
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf))
}

func readDevNodeMultiString(devInst, prop uint32) []string {
	var regType uint32
	buf := make([]uint16, 1024)
	bufBytes := uint32(len(buf) * 2)
	ret, _, _ := procCMGetDevNodeRegistryPropW.Call(
		uintptr(devInst),
		uintptr(prop),
		uintptr(unsafe.Pointer(&regType)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&bufBytes)),
		0,
	)
	if ret != 0 || bufBytes < 2 {
		return nil
	}
	return splitMultiUTF16(buf[:bufBytes/2])
}

func splitMultiUTF16(buf []uint16) []string {
	var out []string
	start := 0
	for i, ch := range buf {
		if ch == 0 {
			if i > start {
				out = append(out, syscall.UTF16ToString(buf[start:i]))
			}
			start = i + 1
			if start < len(buf) && buf[start] == 0 {
				break
			}
		}
	}
	return out
}
