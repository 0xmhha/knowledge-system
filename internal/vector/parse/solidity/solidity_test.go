package solidity

import (
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

func TestParseExtractsContractMembers(t *testing.T) {
	src := []byte(`// SPDX-License-Identifier: MIT
pragma solidity ^0.8.0;

interface IERC20 {
    function totalSupply() external view returns (uint256);
}

contract Token {
    event Transfer(address indexed from, address indexed to, uint256 value);

    mapping(address => uint256) private _balances;

    modifier onlyPositive(uint256 amount) {
        require(amount > 0, "zero amount");
        _;
    }

    constructor() {}

    function totalSupply() public view returns (uint256) {
        return 0;
    }

    function transfer(address to, uint256 amount)
        external
        onlyPositive(amount)
        returns (bool)
    {
        emit Transfer(msg.sender, to, amount);
        return true;
    }
}
`)
	spans, err := New().Parse("token.sol", src)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	want := map[string]types.SymbolKind{
		"IERC20":             types.KindInterface,
		"IERC20.totalSupply": types.KindMethod,
		"Token":              types.KindContract,
		"Token.Transfer":     types.KindEvent,
		"Token.onlyPositive": types.KindModifier,
		"Token.constructor":  types.KindMethod,
		"Token.totalSupply":  types.KindMethod,
		"Token.transfer":     types.KindMethod,
	}
	got := map[string]types.SymbolKind{}
	for _, s := range spans {
		got[s.Name] = s.Kind
	}
	for name, kind := range want {
		if got[name] != kind {
			t.Errorf("missing/wrong kind for %s: got %s, want %s", name, got[name], kind)
		}
	}
}

func TestParseLibraryAsContract(t *testing.T) {
	src := []byte(`// SPDX-License-Identifier: MIT
pragma solidity ^0.8.0;

library SafeMath {
    function add(uint256 a, uint256 b) internal pure returns (uint256) {
        return a + b;
    }
}
`)
	spans, err := New().Parse("sm.sol", src)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	var libFound, fnFound bool
	for _, s := range spans {
		if s.Name == "SafeMath" && s.Kind == types.KindContract {
			libFound = true
		}
		if s.Name == "SafeMath.add" && s.Kind == types.KindMethod {
			fnFound = true
		}
	}
	if !libFound {
		t.Errorf("library SafeMath not extracted as Contract: %+v", spans)
	}
	if !fnFound {
		t.Errorf("library method add not extracted: %+v", spans)
	}
}

func TestParseHandlesStructAndEnum(t *testing.T) {
	src := []byte(`// SPDX-License-Identifier: MIT
pragma solidity ^0.8.0;

contract Box {
    enum Color { Red, Green, Blue }

    struct Item {
        uint256 id;
        string name;
    }
}
`)
	spans, _ := New().Parse("box.sol", src)
	var enumOK, structOK bool
	for _, s := range spans {
		if s.Name == "Box.Color" && s.Kind == types.KindType {
			enumOK = true
		}
		if s.Name == "Box.Item" && s.Kind == types.KindStruct {
			structOK = true
		}
	}
	if !enumOK {
		t.Errorf("enum Color not extracted as KindType: %+v", spans)
	}
	if !structOK {
		t.Errorf("struct Item not extracted as KindStruct: %+v", spans)
	}
}

func TestParsePreservesLeadingNatSpecComments(t *testing.T) {
	src := []byte(`// SPDX-License-Identifier: MIT
pragma solidity ^0.8.0;

/**
 * @title VaultInterface
 * @notice Interface for collateral custody.
 */
interface IVault {
    /// @dev INVARIANT: returns current staked balance.
    function balanceOf(address owner) external view returns (uint256);
}

// Plain single-slash comment must not be captured as NatSpec.
contract Vault {
    /// @notice Emitted on deposit.
    event Deposited(address indexed account, uint256 amount);

    /// @dev Guards reentrant entries.
    modifier nonReentrant() {
        _;
    }

    /// @notice Deposit assets into the vault.
    /// @dev INVARIANT: balance increases by exact msg.value.
    function deposit() external payable nonReentrant {
        emit Deposited(msg.sender, msg.value);
    }
}
`)
	spans, err := New().Parse("vault.sol", src)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	byName := map[string]struct {
		start int
		text  string
	}{}
	for _, s := range spans {
		byName[s.Name] = struct {
			start int
			text  string
		}{s.StartLine, s.Text}
	}

	iface, ok := byName["IVault"]
	if !ok || iface.start != 4 || !strings.Contains(iface.text, "@notice Interface for collateral custody.") {
		t.Errorf("IVault span missing /** */ NatSpec: ok=%v %+v", ok, iface)
	}

	bal, ok := byName["IVault.balanceOf"]
	if !ok || bal.start != 9 || !strings.Contains(bal.text, "INVARIANT: returns current staked balance") {
		t.Errorf("IVault.balanceOf span missing /// @dev NatSpec: ok=%v %+v", ok, bal)
	}

	vault, ok := byName["Vault"]
	if !ok || vault.start != 14 || strings.Contains(vault.text, "Plain single-slash comment") {
		t.Errorf("Vault span should start at line 14 and exclude plain // comment: ok=%v %+v", ok, vault)
	}

	ev, ok := byName["Vault.Deposited"]
	if !ok || ev.start != 15 || !strings.Contains(ev.text, "@notice Emitted on deposit.") {
		t.Errorf("Vault.Deposited span missing NatSpec: ok=%v %+v", ok, ev)
	}

	mod, ok := byName["Vault.nonReentrant"]
	if !ok || mod.start != 18 || !strings.Contains(mod.text, "@dev Guards reentrant entries.") {
		t.Errorf("Vault.nonReentrant span missing NatSpec: ok=%v %+v", ok, mod)
	}

	dep, ok := byName["Vault.deposit"]
	if !ok || dep.start != 23 || !strings.Contains(dep.text, "@dev INVARIANT: balance increases by exact msg.value.") {
		t.Errorf("Vault.deposit span missing multi-line /// NatSpec: ok=%v %+v", ok, dep)
	}
}
