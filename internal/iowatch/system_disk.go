package iowatch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiseeq/aguard/internal/mounts"
)

// Disk — имя диска в /sys/block, который меряет io: device из настройки, а без неё — диск под домашней папкой. По
// имени его не задать: у двух NVMe имена меняются от загрузки к загрузке (22.12.2026).
func (c *Config) Disk(roots Roots) (string, error) {
	if c.Device != "" {
		return c.Device, nil
	}
	list, err := mounts.Read(filepath.Join(roots.Proc, "self", "mountinfo"))
	if err != nil {
		return "", fmt.Errorf("системный диск: %w", err)
	}
	m, ok := mounts.Holding(list, c.Home)
	if !ok {
		return "", fmt.Errorf("%w: %q ни на одном монтировании", ErrNoDevice, c.Home)
	}
	name, err := diskUnder(roots.Block, m.Source)
	if err != nil {
		return "", fmt.Errorf("диск под %s: %w", c.Home, err)
	}
	return name, nil
}

// diskUnder спускается от источника монтирования до диска: dm (LUKS, LVM) → slaves, раздел → его диск.
func diskUnder(blockRoot, source string) (string, error) {
	name, ok := strings.CutPrefix(source, "/dev/")
	if !ok {
		return "", fmt.Errorf("%w: источник %q — не блочное устройство", ErrNoDevice, source)
	}
	if mapped, ok := strings.CutPrefix(name, "mapper/"); ok {
		var err error
		if name, err = mappedDevice(blockRoot, mapped); err != nil {
			return "", err
		}
	}
	for {
		slaves, err := os.ReadDir(filepath.Join(blockRoot, name, "slaves"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("slaves %s: %w", name, err)
		}
		switch len(slaves) {
		case 0:
			return wholeDisk(blockRoot, name)
		case 1:
			name = slaves[0].Name()
		default:
			return "", fmt.Errorf("%w: %s стоит на %d устройствах, задай [io] device", ErrNoDevice, name, len(slaves))
		}
	}
}

// mappedDevice — dm-N по имени из /dev/mapper.
func mappedDevice(blockRoot, mapped string) (string, error) {
	files, err := filepath.Glob(filepath.Join(blockRoot, "dm-*", "dm", "name"))
	if err != nil {
		return "", fmt.Errorf("dm %s: %w", mapped, err)
	}
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("dm %s: %w", mapped, err)
		}
		if strings.TrimSpace(string(b)) == mapped {
			return filepath.Base(filepath.Dir(filepath.Dir(file))), nil
		}
	}
	return "", fmt.Errorf("%w: dm %s нет в %s", ErrNoDevice, mapped, blockRoot)
}

// wholeDisk — диск раздела; в /sys/block лежат только диски, разделы — папками внутри них.
func wholeDisk(blockRoot, name string) (string, error) {
	_, err := os.Stat(filepath.Join(blockRoot, name))
	if err == nil {
		return name, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("диск %s: %w", name, err)
	}
	found, err := filepath.Glob(filepath.Join(blockRoot, "*", name, "partition"))
	if err != nil {
		return "", fmt.Errorf("раздел %s: %w", name, err)
	}
	if len(found) != 1 {
		return "", fmt.Errorf("%w: %s нет в %s", ErrNoDevice, name, blockRoot)
	}
	return filepath.Base(filepath.Dir(filepath.Dir(found[0]))), nil
}
