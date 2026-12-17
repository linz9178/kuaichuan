//go:build windows

package hdc

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	cmGetIDListFilterEnumerator = 0x00000001
	cmGetIDListFilterPresent    = 0x00000100
)

var (
	cfgmgr32DLL             = syscall.NewLazyDLL("cfgmgr32.dll")
	procCMGetDeviceIDSizeW  = cfgmgr32DLL.NewProc("CM_Get_Device_ID_List_SizeW")
	procCMGetDeviceIDListW  = cfgmgr32DLL.NewProc("CM_Get_Device_ID_ListW")
)

// DetectUSBNetState inspects local Windows adapters and present USB devices in read-only mode
// without spawning subprocesses or modifying any network/proxy settings.
func DetectUSBNetState() ([]USBNetAdapter, bool) {
	adapters := detectUSBNetAdaptersWindows()
	applePresent := detectAppleUSBDeviceWindows()
	for _, ad := range adapters {
		if ad.Kind == "ios_usb" {
			applePresent = true
			break
		}
	}
	return adapters, applePresent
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

func detectAppleUSBDeviceWindows() bool {
	if procCMGetDeviceIDSizeW.Find() != nil || procCMGetDeviceIDListW.Find() != nil {
		return false
	}
	filter, err := syscall.UTF16PtrFromString("USB")
	if err != nil {
		return false
	}
	flags := uintptr(cmGetIDListFilterEnumerator | cmGetIDListFilterPresent)

	var charLen uint32
	ret, _, _ := procCMGetDeviceIDSizeW.Call(
		uintptr(unsafe.Pointer(&charLen)),
		uintptr(unsafe.Pointer(filter)),
		flags,
	)
	if ret != 0 || charLen <= 1 {
		return false
	}
	buf := make([]uint16, charLen)
	ret, _, _ = procCMGetDeviceIDListW.Call(
		uintptr(unsafe.Pointer(filter)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(charLen),
		flags,
	)
	if ret != 0 {
		return false
	}

	var ids []string
	start := 0
	for i, ch := range buf {
		if ch == 0 {
			if i > start {
				ids = append(ids, syscall.UTF16ToString(buf[start:i]))
			}
			start = i + 1
			if start < len(buf) && buf[start] == 0 {
				break
			}
		}
	}
	return ParseAppleUSBDevicePresent(ids)
}
