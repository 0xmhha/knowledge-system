#include "account.hpp"

namespace ledger {

void Account::transfer(Account& from, Account& to, int64_t amt) {
    std::lock_guard<std::mutex> g1(from.mu_);
    std::lock_guard<std::mutex> g2(to.mu_);
    from.balance_ -= amt;
    to.balance_ += amt;
}

void Account::transfer_clean(Account& from, Account& to, int64_t amt) {
    std::scoped_lock lock(from.mu_, to.mu_);
    from.balance_ -= amt;
    to.balance_ += amt;
}

}
