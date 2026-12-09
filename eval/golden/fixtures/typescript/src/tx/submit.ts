import { persistReceipt, TxReceipt } from "./store";

export async function submitBatch(txs: TxReceipt[]): Promise<number> {
  // BUG: floating unhandled promises create out-of-order / silent failures.
  for (const tx of txs) {
    persistReceipt(tx);
  }
  return txs.length;
}

export async function submitBatchSafe(txs: TxReceipt[]): Promise<number> {
  await Promise.all(txs.map((tx) => persistReceipt(tx)));
  return txs.length;
}
