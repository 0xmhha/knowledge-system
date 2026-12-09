package com.acme.pay;

import org.springframework.stereotype.Service;

@Service
public class StablePayGateway implements PaymentGateway {
    @Override
    public boolean settle(String account, long cents) {
        return account != null && cents > 0;
    }

    @Override
    public boolean settle(String account) {
        return settle(account, 100L);
    }
}
