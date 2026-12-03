export function formatTokenAmount(wei: bigint, decimals = 18): string {
  const divisor = BigInt(10 ** decimals);
  const whole = wei / divisor;
  return `${whole.toString()} TOK`;
}
