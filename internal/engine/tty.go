package engine

import (
	"os"
	"syscall"
	"unsafe"
)

// tty.go — minimal termios handling (stdlib only, no x/term).

const (
	tcgets = 0x5401
	tcsets = 0x5402
)

type winsize struct {
	Row, Col, Xpixel, Ypixel uint16
}

func IsTerminal(fd uintptr) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, tcgets,
		uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	return errno == 0
}

// MakeRaw puts the terminal in raw mode and returns a restore function.
func MakeRaw(fd uintptr) (func(), error) {
	var old syscall.Termios
	if _, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, tcgets,
		uintptr(unsafe.Pointer(&old)), 0, 0, 0); errno != 0 {
		return nil, errno
	}
	raw := old
	raw.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP |
		syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	raw.Oflag &^= syscall.OPOST
	raw.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cflag &^= syscall.CSIZE | syscall.PARENB
	raw.Cflag |= syscall.CS8
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if _, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, tcsets,
		uintptr(unsafe.Pointer(&raw)), 0, 0, 0); errno != 0 {
		return nil, errno
	}
	return func() {
		syscall.Syscall6(syscall.SYS_IOCTL, fd, tcsets,
			uintptr(unsafe.Pointer(&old)), 0, 0, 0)
	}, nil
}

// GetWinsize returns the terminal size for SIGWINCH forwarding.
func GetWinsize(fd uintptr) (rows, cols uint16, ok bool) {
	var ws winsize
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, fd, syscall.TIOCGWINSZ,
		uintptr(unsafe.Pointer(&ws)), 0, 0, 0)
	if errno != 0 {
		return 0, 0, false
	}
	return ws.Row, ws.Col, true
}

// PipeResize watches watchFd for terminal resizes and forwards SIGWINCH to
// pid. sigwinch must be a channel registered for os.SIGWINCH via signal.Notify.
func PipeResize(watchFd uintptr, pid int, sigwinch <-chan os.Signal, stop <-chan struct{}) {
	if !IsTerminal(watchFd) {
		return
	}
	_, prevCols, ok := GetWinsize(watchFd)
	if !ok {
		return
	}
	for {
		select {
		case <-stop:
			return
		case <-sigwinch:
			rows, cols, ok := GetWinsize(watchFd)
			if ok && (cols != prevCols || rows > 0) {
				prevCols = cols
				syscall.Kill(pid, syscall.SIGWINCH)
			}
		}
	}
}
