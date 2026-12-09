package service

import "errors"

type Vault struct {
	Balance uint64
}

func (v *Vault) Deposit(amount uint64) error {
	if amount == 0 {
		return errors.New("amount must be positive")
	}
	v.Balance += amount
	return nil
}
