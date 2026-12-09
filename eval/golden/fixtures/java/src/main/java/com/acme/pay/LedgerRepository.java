package com.acme.pay;

import java.sql.Connection;
import java.sql.PreparedStatement;
import java.sql.ResultSet;
import java.sql.Statement;

public class LedgerRepository {
    private final Connection conn;

    public LedgerRepository(Connection conn) {
        this.conn = conn;
    }

    public ResultSet findByAccount(String accountId) throws Exception {
        Statement statement = conn.createStatement();
        return statement.executeQuery("SELECT * FROM ledger WHERE id='" + accountId + "'");
    }

    public ResultSet findByAccountSafe(String accountId) throws Exception {
        PreparedStatement ps = conn.prepareStatement("SELECT * FROM ledger WHERE id = ?");
        ps.setString(1, accountId);
        return ps.executeQuery();
    }
}
