package prune

import (
	"fmt"
	"strings"

	"github.com/aiseeq/akit/v2/session"
)

// liveKeys holds the live session IDs, their derived scratchpad names and the scratchpads named by their main and
// subagent transcripts: a fork keeps working in the folder of its parent.
func liveKeys(named *session.NamedScratchpads, projects string, live map[string]bool) (map[string]bool, error) {
	keys := make(map[string]bool, len(live)*2)
	var ids []string
	for id, alive := range live {
		if !alive {
			continue
		}
		id = strings.ToLower(id)
		if session.IsID(id) { // у прочих транскрипта нет, а Read отказал бы всему проходу
			ids = append(ids, id)
		}
		keys[id] = true
		keys[scratchpadRefPrefix+session.ScratchpadNumber(id)] = true
	}
	folders, err := named.Read(projects, ids...)
	if err != nil {
		return nil, fmt.Errorf("folders of live sessions: %w", err)
	}
	for _, pads := range folders {
		for _, pad := range pads {
			switch {
			case pad.Number != "":
				keys[scratchpadRefPrefix+pad.Number] = true
			case pad.ID != "":
				keys[pad.ID] = true
			}
		}
	}
	return keys, nil
}
