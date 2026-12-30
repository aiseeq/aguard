// Package tmpexport — обмен «ноутбук ↔ PC» о временных записях: ноутбук раз в проход tmp вызывает на PC
// `aguard tmp export`, даёт на вход Request и получает Reply. PC отдаёт факты и делает только своё (замер, поиск
// держателей, чистку общих кешей); хозяев, пороги, ступени и письма считает ноутбук (pc-tmp-watch-1229).
package tmpexport

import (
	"time"

	"github.com/aiseeq/akit/v2/pressure"

	"github.com/aiseeq/aguard/internal/record"
)

// Request — что ноутбук просит у PC: значения его собственного раздела [tmp], поэтому пороги на обеих машинах одни.
// Типы настройки (policy.Size, policy.Duration) сюда не кладём: у них есть только разбор из текста, JSON их не вернёт.
type Request struct {
	Ignore     []string      `json:"ignore"`
	Fighters   []string      `json:"fighters"`
	MinEntry   int64         `json:"min_entry"`
	CachePaths []string      `json:"cache_paths"`
	CacheMax   int64         `json:"cache_max"`
	CleanOlder time.Duration `json:"clean_older"`
	Clean      bool          `json:"clean"`   // почистить общие кеши; false — сухой проход
	VarTmp     bool          `json:"var_tmp"` // обойти /var/tmp: срок обхода считает ноутбук
	VarTmpAge  time.Duration `json:"var_tmp_age"`
	StaleAfter time.Duration `json:"stale_after"` // снимок старше — предупреждение в ответе
	Disk       *DiskRequest  `json:"disk,omitempty"`
}

// DiskRequest — вопрос о месте на диске агентов; размеры папок PC считает, только когда свободно меньше SizesBelow.
type DiskRequest struct {
	Path       string   `json:"path"`
	Folders    []string `json:"folders"`
	SizesBelow int64    `json:"sizes_below,omitempty"`
}

// Reply — ответ PC.
type Reply struct {
	At       time.Time         `json:"at"`       // часы PC в момент ответа
	Snapshot record.State      `json:"snapshot"` // записи /tmp; у создателей заполнен Owner.Remote
	Pressure pressure.Memory   `json:"pressure"`
	Holders  map[string]Holder `json:"holders,omitempty"` // путь записи /tmp → процесс, который её сейчас держит
	// Unverified — папка graft merge → почему не узнать, жив ли её graft: письмо велит сначала это проверить.
	Unverified map[string]string `json:"unverified,omitempty"`
	VarTmp     *VarTmp           `json:"var_tmp,omitempty"` // nil — обхода не просили
	Cleaned    []Cleaned         `json:"cleaned,omitempty"`
	Disk       *Disk             `json:"disk,omitempty"`     // nil — не спрашивали или aguard на PC старый
	Problems   []string          `json:"problems,omitempty"` // чего PC не смог: слежение не ведётся, корень не помечен, снимок старый
}

// Holder — процесс PC, которому запись нужна: держит её открытой, работает в ней или создал её и ещё жив.
type Holder struct {
	Pid     int    `json:"pid"`
	Command string `json:"command"`
}

// VarTmp — итог обхода /var/tmp.
type VarTmp struct {
	Present  []VarKey   `json:"present,omitempty"`  // все свои записи верхнего уровня
	Eligible []VarKey   `json:"eligible,omitempty"` // старые, любого размера: первый обход их только засевает
	Entries  []VarEntry `json:"entries,omitempty"`  // из них не меньше min_entry и никем не занятые
	Err      string     `json:"err,omitempty"`      // обход не удался: «чисто» сказать нельзя
}

// VarKey — запись /var/tmp: путь и файл за ним. Номера устройства в ключе нет: btrfs раздаёт его подтому при
// монтировании, и после перезагрузки засеянное и названное стало бы новым.
type VarKey struct {
	Path string `json:"path"`
	Ino  uint64 `json:"ino"`
}

// VarEntry — старая запись /var/tmp.
type VarEntry struct {
	Entry          record.Entry `json:"entry"`
	LastModified   time.Time    `json:"last_modified"`
	UnknownHolders int          `json:"unknown_holders,omitempty"`
}

// Disk — место на диске агентов.
type Disk struct {
	Free       int64    `json:"free"`
	Used       int64    `json:"used"`
	Folders    []Folder `json:"folders,omitempty"`
	FoldersErr string   `json:"folders_err,omitempty"`
	Err        string   `json:"err,omitempty"` // замера нет: диск не смонтирован или не прочитан
}

// Folder — объём одной записи, без учёта сжатия и общих блоков; Err — посчитана не вся, Bytes — сколько успели.
type Folder struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
	Err   string `json:"err,omitempty"`
}

// Cleaned — итог по одному общему кешу больше CacheMax.
type Cleaned struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"` // до чистки
	Files  int    `json:"files,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	Failed int    `json:"failed,omitempty"`
	First  string `json:"first,omitempty"` // первая ошибка
}
