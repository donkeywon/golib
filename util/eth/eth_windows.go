//go:build windows

package eth

import (
	"context"
	"errors"
	"math"
	"unsafe"

	"github.com/donkeywon/golib/errs"
	"golang.org/x/sys/windows"
)

func GetNicSpeed(ctx context.Context, nic string) (int, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	if nic == "" {
		return 0, errs.Errorf("nic is empty")
	}

	const (
		flags = windows.GAA_FLAG_SKIP_UNICAST |
			windows.GAA_FLAG_SKIP_ANYCAST |
			windows.GAA_FLAG_SKIP_MULTICAST |
			windows.GAA_FLAG_SKIP_DNS_SERVER
		maxRetries = 5
	)

	var buf []byte
	size := uint32(15000)
	for i := 0; ; i++ {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(
			windows.AF_UNSPEC,
			flags,
			0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])),
			&size,
		)
		if err == nil {
			if size == 0 {
				return 0, errs.Errorf("nic not found: %s", nic)
			}
			break
		}
		if !errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) {
			return 0, errs.Wrap(err, "GetAdaptersAddresses failed")
		}
		if size <= uint32(len(buf)) {
			return 0, errs.Wrap(err, "GetAdaptersAddresses buffer size did not grow")
		}
		if i+1 >= maxRetries {
			return 0, errs.Wrap(err, "GetAdaptersAddresses exceeded max retries")
		}
	}

	for aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); aa != nil; aa = aa.Next {
		if windows.UTF16PtrToString(aa.FriendlyName) != nic {
			continue
		}
		speedBps := aa.TransmitLinkSpeed
		if speedBps == 0 || speedBps == math.MaxUint64 {
			speedBps = aa.ReceiveLinkSpeed
		}
		if speedBps == 0 || speedBps == math.MaxUint64 {
			return 0, errs.Errorf("nic %s link speed unknown or down", nic)
		}
		speedMbps := speedBps / 1_000_000
		if speedMbps == 0 || speedMbps > math.MaxInt {
			return 0, errs.Errorf("nic %s invalid link speed: %d bps", nic, speedBps)
		}
		return int(speedMbps), nil
	}

	return 0, errs.Errorf("nic not found: %s", nic)
}
