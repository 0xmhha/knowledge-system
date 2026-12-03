package govbind

type VaultTransactor struct{}

func (v *VaultTransactor) Deposit(amount uint64) error {
	if amount == 0 {
		return nil
	}
	return nil
}
