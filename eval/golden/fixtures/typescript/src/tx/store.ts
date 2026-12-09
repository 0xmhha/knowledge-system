export interface TxReceipt {
  txHash: string;
  blockNumber: number;
}

export async function persistReceipt(receipt: TxReceipt): Promise<void> {
  if (!receipt.txHash) {
    throw new Error("missing txHash");
  }
}
