// SPDX-License-Identifier: MIT
pragma solidity ^0.8.24;

import {IERC3009} from "./interfaces/IERC3009.sol";
import {ISignatureTransfer} from "./interfaces/ISignatureTransfer.sol";

/// @title X402BatchSettler (SKELETON, UNAUDITED, NOT FOR PRODUCTION)
/// @notice Settles many payer-signed x402 payment authorizations in one transaction.
///         Every payment still lands on-chain before the resource is delivered; this
///         contract only shares one outer transaction (one nonce, one receipt) across K payments.
/// @dev Design constraints:
///      - No owner, no admin, not upgradeable, no pause, no fee.
///      - Holds no funds: tokens move payer -> payee directly inside the token / Permit2 call.
///      - One failing item never reverts the batch; each item reports its own status.
///      - No external libraries are needed: the contract never transfers tokens itself.
contract X402BatchSettler {
    // ---------------------------------------------------------------------
    // Types
    // ---------------------------------------------------------------------

    enum Kind {
        EIP3009, // token.transferWithAuthorization (USDC and other EIP-3009 tokens)
        PERMIT2 // Permit2.permitTransferFrom with spender = this contract (USDT and other ERC-20)
    }

    enum Status {
        Settled,
        AlreadyUsed, // authorization nonce already consumed (e.g. front-run or settled earlier)
        Expired,
        NotYetValid,
        Reverted, // token / Permit2 call reverted (bad signature, balance, blacklist, ...)
        BadSignatureLength
    }

    /// @param paymentId     Off-chain payment ID, echoed in events for reconciliation.
    /// @param validAfter    EIP-3009 only. Ignored for Permit2.
    /// @param validBefore   EIP-3009 validBefore, or Permit2 deadline.
    /// @param nonce         EIP-3009 bytes32 nonce, or Permit2 uint256 nonce cast to bytes32.
    /// @param signature     EIP-3009: 65 bytes r || s || v. Permit2: raw signature bytes.
    struct Item {
        bytes32 paymentId;
        Kind kind;
        address token;
        address from;
        address to;
        uint256 value;
        uint256 validAfter;
        uint256 validBefore;
        bytes32 nonce;
        bytes signature;
    }

    // ---------------------------------------------------------------------
    // Constants / immutables
    // ---------------------------------------------------------------------

    /// @notice Upper bound on items per batch, so a batch cannot exceed the block or tx gas cap.
    /// @dev OPEN DECISION: tune per chain from measured gasUsed (L1 tx cap is 2^24 gas, EIP-7825).
    uint256 public constant MAX_BATCH_SIZE = 200;

    /// @notice Gas forwarded to each token / Permit2 call. Bounds the damage a hostile token can do.
    /// @dev OPEN DECISION: measure USDC/USDT gasUsed per chain and keep a safety margin.
    uint256 public constant ITEM_GAS_LIMIT = 150_000;

    /// @notice Gas kept back for bookkeeping and the event after each external call.
    uint256 internal constant ITEM_OVERHEAD = 30_000;

    /// @notice Canonical Permit2 (same address on every chain). Constructor arg so tests can use a mock.
    ISignatureTransfer public immutable PERMIT2;

    // ---------------------------------------------------------------------
    // Events / errors
    // ---------------------------------------------------------------------

    event ItemSettled(
        bytes32 indexed paymentId, address indexed token, address indexed from, address to, uint256 value
    );
    event ItemSkipped(bytes32 indexed paymentId, Status status);

    error EmptyBatch();
    error BatchTooLarge(uint256 size, uint256 max);
    /// @dev Reverts the whole batch instead of mislabelling items as failed when the caller
    ///      supplied too little gas (the 63/64 rule could otherwise starve the inner call).
    error InsufficientGasForItem(uint256 index);

    constructor(ISignatureTransfer permit2) {
        PERMIT2 = permit2;
    }

    // ---------------------------------------------------------------------
    // Entry point
    // ---------------------------------------------------------------------

    /// @notice Settles a batch. Permissionless: authorizations are payer-signed to a fixed payee,
    ///         so submitting them on someone's behalf cannot redirect funds.
    /// @dev OPEN DECISION: restrict callers to the facilitator's submitter addresses (would need
    ///      an immutable allowlist and changes the CREATE2 address per allowlist).
    /// @return statuses One status per item, in order. Use eth_call to simulate before sending.
    function settleBatch(Item[] calldata items) external returns (Status[] memory statuses) {
        uint256 n = items.length;
        if (n == 0) revert EmptyBatch();
        if (n > MAX_BATCH_SIZE) revert BatchTooLarge(n, MAX_BATCH_SIZE);

        statuses = new Status[](n);
        for (uint256 i; i < n; ++i) {
            // 64/63 so the forwarded call really receives ITEM_GAS_LIMIT.
            if (gasleft() < (ITEM_GAS_LIMIT * 64) / 63 + ITEM_OVERHEAD) revert InsufficientGasForItem(i);

            Item calldata it = items[i];
            Status s = it.kind == Kind.EIP3009 ? _settle3009(it) : _settlePermit2(it);
            statuses[i] = s;

            if (s == Status.Settled) {
                emit ItemSettled(it.paymentId, it.token, it.from, it.to, it.value);
            } else {
                emit ItemSkipped(it.paymentId, s);
            }
        }
    }

    // ---------------------------------------------------------------------
    // Internal
    // ---------------------------------------------------------------------

    function _settle3009(Item calldata it) internal returns (Status) {
        if (it.signature.length != 65) return Status.BadSignatureLength;
        if (block.timestamp <= it.validAfter) return Status.NotYetValid;
        if (block.timestamp >= it.validBefore) return Status.Expired;

        // try/catch does not catch calls to addresses without code or undecodable return data;
        // either would revert the whole batch, so guard both here.
        if (it.token.code.length == 0) return Status.Reverted;

        // Front-running check: anyone can submit an EIP-3009 authorization directly. If the nonce
        // is already used, the transfer to `to` already happened (or the payer cancelled it);
        // the facilitator must reconcile via the token's AuthorizationUsed / Transfer events.
        (bool ok, bool used) = _authorizationUsed(it.token, it.from, it.nonce);
        if (!ok) return Status.Reverted;
        if (used) return Status.AlreadyUsed;

        bytes32 r = bytes32(it.signature[0:32]);
        bytes32 sig_s = bytes32(it.signature[32:64]);
        uint8 v = uint8(it.signature[64]);

        // Revert data is deliberately not captured, so a hostile token cannot grief with huge returndata.
        try IERC3009(it.token).transferWithAuthorization{gas: ITEM_GAS_LIMIT}(
            it.from, it.to, it.value, it.validAfter, it.validBefore, it.nonce, v, r, sig_s
        ) {
            return Status.Settled;
        } catch {
            return Status.Reverted;
        }
    }

    /// @dev Low-level staticcall that copies at most 32 bytes of return data.
    function _authorizationUsed(address token, address from, bytes32 nonce)
        internal
        view
        returns (bool ok, bool used)
    {
        bytes memory data = abi.encodeCall(IERC3009.authorizationState, (from, nonce));
        uint256 g = ITEM_GAS_LIMIT;
        assembly ("memory-safe") {
            let success := staticcall(g, token, add(data, 0x20), mload(data), 0x00, 0x20)
            ok := and(success, gt(returndatasize(), 0x1f))
            used := iszero(iszero(mload(0x00)))
        }
    }

    function _settlePermit2(Item calldata it) internal returns (Status) {
        if (block.timestamp > it.validBefore) return Status.Expired;

        uint256 nonce = uint256(it.nonce);
        try PERMIT2.nonceBitmap{gas: ITEM_GAS_LIMIT}(it.from, nonce >> 8) returns (uint256 bitmap) {
            if (bitmap & (uint256(1) << (nonce & 0xff)) != 0) return Status.AlreadyUsed;
        } catch {
            return Status.Reverted;
        }

        ISignatureTransfer.PermitTransferFrom memory permit = ISignatureTransfer.PermitTransferFrom({
            permitted: ISignatureTransfer.TokenPermissions({token: it.token, amount: it.value}),
            nonce: nonce,
            deadline: it.validBefore
        });
        ISignatureTransfer.SignatureTransferDetails memory details =
            ISignatureTransfer.SignatureTransferDetails({to: it.to, requestedAmount: it.value});

        try PERMIT2.permitTransferFrom{gas: ITEM_GAS_LIMIT}(permit, details, it.from, it.signature) {
            return Status.Settled;
        } catch {
            return Status.Reverted;
        }
    }
}
