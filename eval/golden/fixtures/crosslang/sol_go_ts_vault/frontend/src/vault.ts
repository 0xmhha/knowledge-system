export class VaultClient {
  async deposit(amount: bigint): Promise<void> {
    if (amount <= 0n) {
      throw new Error("amount must be positive");
    }
  }
}
