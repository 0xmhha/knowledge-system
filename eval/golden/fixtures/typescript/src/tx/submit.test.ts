import { submitBatchSafe } from "./submit";

export async function testSubmitBatchSmoke(): Promise<void> {
  await submitBatchSafe([{ txHash: "0x1", blockNumber: 1 }]);
}
