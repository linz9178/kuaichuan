//go:build windows

package hdc

import (
	"fmt"
	"sort"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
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
	procCMGetParent               = cfgmgr32DLL.NewProc("CM_Get_Parent")
	procCMGetDeviceIDW            = cfgmgr32DLL.NewProc("CM_Get_Device_IDW")
)

// DetectUSBNetState inspects local Windows adapters and present USB devices in read-only mode
// without spawning subprocesses or modifying any network/proxy settings.
func DetectUSBNetState() USBProbeResult {
	var res USBProbeResult
	ids := listPresentUSBDeviceIDsWindows()
	res.AppleUSB = ParseAppleUSBDevicePresent(ids)

	phoneParentIDs := make(map[string]bool)
	phoneVIDPIDs := make(map[string]bool)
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
		if parentID := getParentDeviceID(devInst); parentID != "" {
			phoneParentIDs[strings.ToUpper(parentID)] = true
		}
		if vid, pid, ok := extractUSBVIDPID(id); ok && pid != "" {
			phoneVIDPIDs[vid+":"+pid] = true
		}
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

	res.Adapters = detectUSBNetAdaptersWindows(phoneParentIDs, phoneVIDPIDs)
	for _, ad := range res.Adapters {
		if ad.Kind == "ios_usb" {
			res.AppleUSB = true
			break
		}
	}
	return res
}

func detectUSBNetAdaptersWindows(phoneParentIDs, phoneVIDPIDs map[string]bool) []USBNetAdapter {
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
		candKind, ok := ClassifyUSBNetAdapter(friendly, desc)
		if !ok {
			continue
		}

		// Hardware-verify the network interface against its Windows PnP USB instance ID so
		// ordinary USB-C docks / wired Ethernet adapters (e.g. USB NCM Host Device, Apple PID_1402)
		// are never mistaken for smartphones and never auto-bind the HTTP server on a LAN IP.
		adapterGUID := windows.BytePtrToString(aa.AdapterName)
		pnpID := readAdapterPnpInstanceID(adapterGUID)
		hasPhoneSibling := false
		if pnpID != "" {
			if devInst := locateDevNode(pnpID); devInst != 0 {
				if parentID := getParentDeviceID(devInst); parentID != "" && phoneParentIDs[strings.ToUpper(parentID)] {
					hasPhoneSibling = true
				}
			}
			if !hasPhoneSibling {
				if vid, pid, ok := extractUSBVIDPID(pnpID); ok && pid != "" && phoneVIDPIDs[vid+":"+pid] {
					hasPhoneSibling = true
				}
			}
		}
		kind, verified := VerifyUSBNetAdapterPnP(candKind, pnpID, hasPhoneSibling)
		if !verified {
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

func readAdapterPnpInstanceID(adapterGUID string) string {
	guid := strings.TrimSpace(adapterGUID)
	if guid == "" {
		return ""
	}
	keyPath := `SYSTEM\CurrentControlSet\Control\Network\{4D36E972-E325-11CE-BFC1-08002BE10318}\` + guid + `\Connection`
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, keyPath, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	val, _, err := k.GetStringValue("PnpInstanceID")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(val)
}

func getParentDeviceID(devInst uint32) string {
	if devInst == 0 || procCMGetParent.Find() != nil || procCMGetDeviceIDW.Find() != nil {
		return ""
	}
	var parent uint32
	ret, _, _ := procCMGetParent.Call(uintptr(unsafe.Pointer(&parent)), uintptr(devInst), 0)
	if ret != 0 || parent == 0 {
		return ""
	}
	buf := make([]uint16, 260)
	ret, _, _ = procCMGetDeviceIDW.Call(uintptr(parent), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
	if ret != 0 {
		return ""
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf))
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
