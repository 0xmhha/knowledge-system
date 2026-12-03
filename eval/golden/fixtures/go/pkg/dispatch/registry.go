package dispatch

import "fmt"

var registry = map[string]func([]byte) error{
	"boho": activateBohoFork,
}

// DispatchFork looks up and executes a registered hardfork upgrade handler.
func DispatchFork(name string, raw []byte) error {
	fn, ok := registry[name]
	if !ok {
		return fmt.Errorf("unknown fork: %s", name)
	}
	return fn(raw)
}

func activateBohoFork(raw []byte) error {
	if len(raw) == 0 {
		return fmt.Errorf("boho fork requires non-empty payload")
	}
	return nil
}
