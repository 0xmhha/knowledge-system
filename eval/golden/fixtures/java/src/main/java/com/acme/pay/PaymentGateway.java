package com.acme.pay;

public interface PaymentGateway {
    boolean settle(String account, long cents);
    boolean settle(String account);
}
