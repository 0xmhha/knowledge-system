//go:build !race

package composer_test

import "time"

const ontologyWarmSLA = 15 * time.Millisecond
