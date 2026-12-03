package com.acme.pay;

import java.sql.ResultSet;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PathVariable;
import org.springframework.web.bind.annotation.RestController;

@RestController
public class LedgerController {
    @Autowired
    private LedgerRepository repository;

    @GetMapping("/ledger/{accountId}")
    public ResultSet getAccount(@PathVariable String accountId) throws Exception {
        return repository.findByAccount(accountId);
    }
}
