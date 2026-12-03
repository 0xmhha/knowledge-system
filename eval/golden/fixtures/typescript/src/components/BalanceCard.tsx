import { formatTokenAmount as fmt } from "@/utils";

export interface BalanceCardProps {
  balanceWei: bigint;
}

export function BalanceCard(props: BalanceCardProps): string {
  return fmt(props.balanceWei, 18);
}
