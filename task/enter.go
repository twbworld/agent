package task

import "github.com/twbworld/agent/utils"

type Manager struct {
	keywordReloadDebouncer *utils.Debouncer
}

func NewManager() *Manager {
	return &Manager{
		keywordReloadDebouncer: utils.NewDebouncer(),
	}
}
