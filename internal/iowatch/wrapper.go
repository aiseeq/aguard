package iowatch

import (
	"regexp"
	"strings"
)

var (
	classUnsafe = regexp.MustCompile(`[^a-z0-9]+`)
	// classTail — номер экземпляра в имени: -<pid>, (<pid>), -<hex id>; один класс у всех экземпляров.
	classTail = regexp.MustCompile(`(?:[-@][0-9]+|\([0-9]+\)|-[0-9a-f]{12,})$`)
)

// processClass — имя процесса без номера экземпляра: строчные латиница и цифры через дефис.
func processClass(name string) string {
	return strings.Trim(classUnsafe.ReplaceAllString(strings.ToLower(classTail.ReplaceAllString(name, "")), "-"), "-")
}

// isWrapper — имя процесса есть среди обёрток из [io] wrappers.
func isWrapper(name string, wrappers []string) bool {
	class := processClass(name)
	if class == "" {
		return false
	}
	for _, wrapper := range wrappers {
		if processClass(wrapper) == class {
			return true
		}
	}
	return false
}
