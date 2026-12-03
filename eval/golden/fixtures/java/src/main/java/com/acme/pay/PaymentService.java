package com.acme.pay;

import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.stereotype.Service;

@Service
public class PaymentService {
    @Autowired
    private PaymentGateway gateway;

    public boolean process(String account, long cents) {
        return gateway.settle(account, cents);
    }
}
