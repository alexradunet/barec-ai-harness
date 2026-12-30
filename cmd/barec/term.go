// The terminal: whether a descriptor is one, how wide it is, and its settings.
package main

import "golang.org/x/sys/unix"

func isatty(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	return err == nil
}

// termColumns is the width of the terminal fd is, 0 when it is none or does not say.
func termColumns(fd int) int {
	if fd < 0 {
		return 0
	}
	ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil {
		return 0
	}
	return int(ws.Col)
}

func termGet(fd int) (*unix.Termios, error) {
	return unix.IoctlGetTermios(fd, ioctlGetTermios)
}

func termSet(fd int, t *unix.Termios) error {
	return unix.IoctlSetTermios(fd, ioctlSetTermios, t)
}
