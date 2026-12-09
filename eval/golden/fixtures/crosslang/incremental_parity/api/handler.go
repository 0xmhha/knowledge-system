package api

import "fixture/service"

type Handler struct {
	Vault *service.Vault
}

func (h *Handler) HandleDeposit(amount uint64) error {
	return h.Vault.Deposit(amount)
}
