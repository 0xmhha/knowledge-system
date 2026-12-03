#pragma once
#include <cstdint>
#include <mutex>

namespace ledger {

class Account {
public:
    std::mutex mu_;
    int64_t balance_;

    static void transfer(Account& from, Account& to, int64_t amt);
    static void transfer_clean(Account& from, Account& to, int64_t amt);
};

}
