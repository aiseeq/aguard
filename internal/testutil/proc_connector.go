package testutil

import (
	"encoding/binary"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// ProcConnector — подписка на события процессов ядра без прав root (ядро 6.6 и новее): тестам слежения нужны
// настоящие события, а не помощник aguard. Буфер — сколько ядро даёт без CAP_NET_ADMIN (rmem_max): в обычном на
// занятой машине события теряются, и тест падает.
func ProcConnector() (*os.File, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.NETLINK_CONNECTOR)
	if err != nil {
		return nil, fmt.Errorf("proc connector: %w", err)
	}
	f := os.NewFile(uintptr(fd), "proc connector")
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 8<<20); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("proc connector: буфер: %w", err)
	}
	msg := make([]byte, 16+20+4) // nlmsghdr, cn_msg, op
	binary.LittleEndian.PutUint32(msg[0:], uint32(len(msg)))
	binary.LittleEndian.PutUint16(msg[4:], unix.NLMSG_DONE)
	binary.LittleEndian.PutUint32(msg[12:], uint32(os.Getpid()))
	binary.LittleEndian.PutUint32(msg[16:], 1) // CN_IDX_PROC
	binary.LittleEndian.PutUint32(msg[20:], 1) // CN_VAL_PROC
	binary.LittleEndian.PutUint16(msg[32:], 4)
	binary.LittleEndian.PutUint32(msg[36:], 1) // PROC_CN_MCAST_LISTEN
	err = unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: 1})
	if err == nil {
		err = unix.Sendto(fd, msg, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK})
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("proc connector: подписка: %w", err)
	}
	return f, nil
}
