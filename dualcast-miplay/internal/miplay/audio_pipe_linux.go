package miplay

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

func setAudioPipeCapacity(pipe io.Closer, size int) (int, error) {
	file, ok := pipe.(*os.File)
	if !ok {
		return 0, fmt.Errorf("decoder pipe is not an OS file")
	}
	conn, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var capacity uintptr
	var operationErr syscall.Errno
	if err := conn.Control(func(fd uintptr) {
		capacity, _, operationErr = syscall.Syscall(syscall.SYS_FCNTL, fd,
			uintptr(syscall.F_SETPIPE_SZ), uintptr(size))
	}); err != nil {
		return 0, err
	}
	if operationErr != 0 {
		return 0, operationErr
	}
	return int(capacity), nil
}
