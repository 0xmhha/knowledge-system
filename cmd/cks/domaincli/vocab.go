package domaincli

import (
	"fmt"
	"strings"
)

const supportedGlossarySchemaVersion = 1

func validateGlossarySchema(g glossaryFile) error {
	if g.Version != 0 && g.Version != supportedGlossarySchemaVersion {
		return fmt.Errorf("vocab: unsupported schema version %d (want %d)", g.Version, supportedGlossarySchemaVersion)
	}
	for i, e := range g.Entries {
		if len(e.Aliases) == 0 {
			return fmt.Errorf("vocab: entry %d has no aliases", i)
		}
		nonBlank := 0
		for _, a := range e.Aliases {
			if strings.TrimSpace(a) != "" {
				nonBlank++
			}
		}
		if nonBlank == 0 {
			return fmt.Errorf("vocab: entry %d has only blank aliases", i)
		}
	}
	return nil
}
