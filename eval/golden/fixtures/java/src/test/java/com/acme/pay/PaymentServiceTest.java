package com.acme.pay;

public class PaymentServiceTest {
    public void testSettleSmoke() {
        StablePayGateway gw = new StablePayGateway();
        assert gw.settle("acct-1", 100L);
    }
}
