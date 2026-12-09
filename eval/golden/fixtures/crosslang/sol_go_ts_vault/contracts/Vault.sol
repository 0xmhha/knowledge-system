// SPDX-License-Identifier: MIT
pragma solidity ^0.8.20;

contract Vault {
    error InsufficientBalance(uint256 have, uint256 want);
    event Deposit(address indexed user, uint256 amount);

    function deposit(uint256 amount) external {
        if (amount == 0) {
            revert InsufficientBalance(0, 1);
        }
        emit Deposit(msg.sender, amount);
    }
}
