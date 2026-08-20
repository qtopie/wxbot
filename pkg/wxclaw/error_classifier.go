package wxclaw

import (
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
)

type NetworkErrorKind string

const (
	NetworkErrorDNS     NetworkErrorKind = "dns"
	NetworkErrorTCP     NetworkErrorKind = "tcp"
	NetworkErrorTLS     NetworkErrorKind = "tls"
	NetworkErrorTimeout NetworkErrorKind = "timeout"
	NetworkErrorUnknown NetworkErrorKind = "unknown"
)

// ClassifyNetworkError inspects an error and classifies it into a structured NetworkErrorKind.
func ClassifyNetworkError(err error) NetworkErrorKind {
	if err == nil {
		return ""
	}

	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return NetworkErrorTimeout
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return NetworkErrorDNS
	}

	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Timeout() {
			return NetworkErrorTimeout
		}
		var sysErr *os.SyscallError
		if errors.As(opErr.Err, &sysErr) {
			if errors.Is(sysErr.Err, syscall.ECONNREFUSED) || errors.Is(sysErr.Err, syscall.ECONNRESET) {
				return NetworkErrorTCP
			}
		}
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return NetworkErrorTimeout
		}
		return ClassifyNetworkError(urlErr.Err)
	}

	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return NetworkErrorTLS
	}

	errStr := strings.ToLower(err.Error())
	switch {
	case strings.Contains(errStr, "timeout") || strings.Contains(errStr, "deadline exceeded"):
		return NetworkErrorTimeout
	case strings.Contains(errStr, "connection refused") || strings.Contains(errStr, "connection reset"):
		return NetworkErrorTCP
	case strings.Contains(errStr, "no such host") || strings.Contains(errStr, "dns"):
		return NetworkErrorDNS
	case strings.Contains(errStr, "tls") || strings.Contains(errStr, "certificate") || strings.Contains(errStr, "handshake"):
		return NetworkErrorTLS
	default:
		return NetworkErrorUnknown
	}
}
