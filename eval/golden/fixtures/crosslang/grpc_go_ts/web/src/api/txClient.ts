export class TxApiClient {
  async submitTx(gasTipCap: number): Promise<string> {
    return `tip:${gasTipCap}`;
  }
}
