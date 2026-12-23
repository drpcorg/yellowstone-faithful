package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strconv"

	"github.com/gagliardetto/solana-go"
	cidlink "github.com/ipld/go-ipld-prime/linking/cid"
	"github.com/mr-tron/base58"
	"github.com/rpcpool/yellowstone-faithful/compactindexsized"
	"github.com/rpcpool/yellowstone-faithful/ipld/ipldbindcode"
	"github.com/rpcpool/yellowstone-faithful/slottools"
	solanablockrewards "github.com/rpcpool/yellowstone-faithful/solana-block-rewards"
	"github.com/rpcpool/yellowstone-faithful/third_party/solana_proto/confirmed_block"
	"github.com/rpcpool/yellowstone-faithful/tooling"
	"github.com/sourcegraph/jsonrpc2"
	"golang.org/x/sync/semaphore"
)

const (
	maxInflationRewardAddresses = 32
	maxInflationRewardsInFlight = 4
)

var inflationRewardsInFlight = semaphore.NewWeighted(maxInflationRewardsInFlight)

type inflationReward struct {
	Epoch         uint64  `json:"epoch"`
	EffectiveSlot uint64  `json:"effectiveSlot"`
	Amount        uint64  `json:"amount"`
	PostBalance   uint64  `json:"postBalance"`
	Commission    *uint8  `json:"commission"`
	CommissionBps *uint16 `json:"commissionBps,omitempty"`
}

func newInflationReward(epoch uint64, slot uint64, reward *confirmed_block.Reward) *inflationReward {
	amount := reward.Lamports
	if amount < 0 {
		amount = -amount
	}
	out := &inflationReward{
		Epoch:         epoch,
		EffectiveSlot: slot,
		Amount:        uint64(amount),
		PostBalance:   reward.PostBalance,
	}
	if commission, err := strconv.ParseUint(reward.Commission, 10, 8); err == nil {
		value := uint8(commission)
		out.Commission = &value
	}
	if commissionBps, err := strconv.ParseUint(reward.CommissionBps, 10, 16); err == nil {
		value := uint16(commissionBps)
		out.CommissionBps = &value
	}
	return out
}

func invalidParams(message string) *jsonrpc2.Error {
	return &jsonrpc2.Error{Code: jsonrpc2.CodeInvalidParams, Message: message}
}

func parseGetInflationRewardRequest(raw *json.RawMessage) ([]solana.PublicKey, *uint64, error) {
	if raw == nil {
		return nil, nil, invalidParams("Invalid params")
	}
	var params []json.RawMessage
	if err := fasterJson.Unmarshal(*raw, &params); err != nil || len(params) == 0 || len(params) > 2 {
		return nil, nil, invalidParams("Invalid params")
	}
	var encoded []string
	if err := fasterJson.Unmarshal(params[0], &encoded); err != nil {
		return nil, nil, invalidParams("Invalid params")
	}
	if len(encoded) > maxInflationRewardAddresses {
		return nil, nil, invalidParams(fmt.Sprintf("Too many inputs provided; max %d", maxInflationRewardAddresses))
	}
	addresses := make([]solana.PublicKey, len(encoded))
	for i, address := range encoded {
		decoded, err := base58.Decode(address)
		if err != nil {
			return nil, nil, invalidParams("Invalid param: Invalid")
		}
		if len(decoded) != solana.PublicKeyLength {
			return nil, nil, invalidParams("Invalid param: WrongSize")
		}
		copy(addresses[i][:], decoded)
	}
	var config struct {
		Epoch *uint64 `json:"epoch"`
	}
	if len(params) == 2 && len(params[1]) > 0 {
		if err := fasterJson.Unmarshal(params[1], &config); err != nil {
			return nil, nil, invalidParams("Invalid params")
		}
	}
	return addresses, config.Epoch, nil
}

func (multi *MultiEpoch) handleGetInflationReward(ctx context.Context, conn *requestContext, req *jsonrpc2.Request) (*jsonrpc2.Error, error) {
	rewards, err := multi.getInflationReward(ctx, req.Params)
	if err != nil {
		var rpcErr *jsonrpc2.Error
		if errors.As(err, &rpcErr) {
			return rpcErr, err
		}
		return &jsonrpc2.Error{
			Code:    jsonrpc2.CodeInternalError,
			Message: "Internal error",
		}, fmt.Errorf("failed to get inflation reward: %w", err)
	}
	if err := conn.Reply(ctx, req.ID, rewards); err != nil {
		return nil, fmt.Errorf("failed to reply: %w", err)
	}
	return nil, nil
}

func (multi *MultiEpoch) getInflationReward(ctx context.Context, params *json.RawMessage) ([]*inflationReward, error) {
	addresses, requestedEpoch, err := parseGetInflationRewardRequest(params)
	if err != nil {
		return nil, err
	}
	var epoch uint64
	if requestedEpoch != nil {
		epoch = *requestedEpoch
	} else {
		newestEpoch, err := multi.GetMostRecentAvailableEpochNumber()
		if err != nil {
			return nil, err
		}
		epoch = max(newestEpoch, 1) - 1
	}
	if err := inflationRewardsInFlight.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer inflationRewardsInFlight.Release(1)

	boundaryEpoch, err := multi.GetEpoch(epoch + 1)
	if err != nil {
		return nil, &jsonrpc2.Error{
			Code:    CodeNotAvailable,
			Message: fmt.Sprintf("Epoch %d is not available", epoch+1),
		}
	}
	firstSlot, lastSlot := slottools.CalcEpochLimits(epoch + 1)
	boundary, err := firstBlockIn(ctx, boundaryEpoch, firstSlot, lastSlot)
	if errors.Is(err, compactindexsized.ErrNotFound) {
		return nil, &jsonrpc2.Error{
			Code:    CodeNotAvailable,
			Message: fmt.Sprintf("Block not available for slot %d", firstSlot),
		}
	}
	if err != nil {
		return nil, err
	}
	boundarySlot := uint64(boundary.Slot)
	if boundary.GetParentSlot() >= firstSlot {
		return nil, &jsonrpc2.Error{
			Code: CodeSlotNotEpochBoundary,
			Message: fmt.Sprintf(
				"Rewards cannot be found because slot %d is not the epoch boundary. This may be due to gap in the queried node's local ledger or long-term storage",
				boundarySlot,
			),
		}
	}
	boundaryRewards, err := blockRewards(ctx, boundaryEpoch, boundary)
	if err != nil {
		return nil, err
	}
	partitioned := boundaryRewards.NumPartitions != nil

	wanted := make([]string, len(addresses))
	for i, address := range addresses {
		wanted[i] = address.String()
	}
	found := make(map[string]*inflationReward, len(addresses))
	collectInflationRewards(found, boundaryRewards, epoch, boundarySlot, wanted, true, !partitioned)

	if partitioned {
		numPartitions := boundaryRewards.NumPartitions.NumPartitions
		collect := func(block *ipldbindcode.Block, wanted []string) error {
			rewards, err := blockRewards(ctx, boundaryEpoch, block)
			if err != nil {
				return err
			}
			collectInflationRewards(found, rewards, epoch, uint64(block.Slot), wanted, false, true)
			return nil
		}
		isFound := func(address string) bool {
			return found[address] != nil
		}
		seedEpoch, err := multi.GetEpoch(epoch)
		if err == nil {
			seed, err := lastEntryHash(ctx, seedEpoch, boundary.GetParentSlot())
			if err != nil {
				return nil, err
			}
			byPartition := make(map[uint64][]string)
			for i, address := range addresses {
				if !isFound(wanted[i]) {
					partition := rewardPartition(seed, address, numPartitions)
					byPartition[partition] = append(byPartition[partition], wanted[i])
				}
			}
			for partition, wantedInPartition := range byPartition {
				block, err := partitionBlock(ctx, boundaryEpoch, boundary, partition, lastSlot)
				if err != nil {
					return nil, err
				}
				if err := collect(block, wantedInPartition); err != nil {
					return nil, err
				}
			}
		} else {
			pending := slices.DeleteFunc(slices.Clone(wanted), isFound)
			block := boundary
			for partition := uint64(0); partition < numPartitions && len(pending) > 0; partition++ {
				block, err = firstBlockIn(ctx, boundaryEpoch, uint64(block.Slot)+1, lastSlot)
				if err != nil {
					return nil, err
				}
				if err := collect(block, pending); err != nil {
					return nil, err
				}
				pending = slices.DeleteFunc(pending, isFound)
			}
		}
	}

	out := make([]*inflationReward, len(addresses))
	for i := range addresses {
		out[i] = found[wanted[i]]
	}
	return out, nil
}

func collectInflationRewards(
	found map[string]*inflationReward,
	rewards *confirmed_block.Rewards,
	epoch uint64,
	slot uint64,
	wanted []string,
	voting bool,
	staking bool,
) {
	for _, reward := range rewards.Rewards {
		switch reward.RewardType {
		case confirmed_block.RewardType_Voting:
			if !voting {
				continue
			}
		case confirmed_block.RewardType_Staking, confirmed_block.RewardType_DeactivatedStake:
			if !staking {
				continue
			}
		default:
			continue
		}
		if slices.Contains(wanted, reward.Pubkey) {
			found[reward.Pubkey] = newInflationReward(epoch, slot, reward)
		}
	}
}

func firstBlockIn(ctx context.Context, epoch *Epoch, slot uint64, lastSlot uint64) (*ipldbindcode.Block, error) {
	for ; slot <= lastSlot; slot++ {
		block, _, err := epoch.GetBlock(ctx, slot)
		if errors.Is(err, compactindexsized.ErrNotFound) || (err == nil && uint64(block.Slot) != slot) {
			continue
		}
		return block, err
	}
	return nil, compactindexsized.ErrNotFound
}

func partitionBlock(ctx context.Context, epoch *Epoch, boundary *ipldbindcode.Block, partition uint64, lastSlot uint64) (*ipldbindcode.Block, error) {
	boundaryHeight, ok := boundary.GetBlockHeight()
	if !ok {
		return nil, fmt.Errorf("block %d has no height", boundary.Slot)
	}
	wantedHeight := boundaryHeight + 1 + partition
	slot := uint64(boundary.Slot) + 1 + partition
	for {
		block, err := firstBlockIn(ctx, epoch, slot, lastSlot)
		if err != nil {
			return nil, fmt.Errorf("failed to find the block of reward partition %d: %w", partition, err)
		}
		height, ok := block.GetBlockHeight()
		if !ok || height > wantedHeight {
			return nil, fmt.Errorf("block %d does not lead to height %d of reward partition %d", block.Slot, wantedHeight, partition)
		}
		if height == wantedHeight {
			return block, nil
		}
		slot = uint64(block.Slot) + wantedHeight - height
	}
}

func blockRewards(ctx context.Context, epoch *Epoch, block *ipldbindcode.Block) (*confirmed_block.Rewards, error) {
	rewardsCid, ok := block.GetRewards()
	if !ok {
		return &confirmed_block.Rewards{}, nil
	}
	node, err := epoch.GetRewardsByCid(ctx, rewardsCid)
	if err != nil {
		return nil, err
	}
	compressed, err := ipldbindcode.LoadDataFromDataFrames(&node.Data, epoch.GetDataFrameByCid)
	if err != nil {
		return nil, fmt.Errorf("failed to load rewards of block %d: %w", block.Slot, err)
	}
	encoded, err := tooling.DecompressZstd(compressed)
	if err != nil {
		return nil, fmt.Errorf("failed to decompress rewards of block %d: %w", block.Slot, err)
	}
	rewards, err := solanablockrewards.ParseRewards(encoded)
	if err != nil {
		return nil, fmt.Errorf("failed to parse rewards of block %d: %w", block.Slot, err)
	}
	return rewards, nil
}

func lastEntryHash(ctx context.Context, epoch *Epoch, slot uint64) ([]byte, error) {
	block, err := firstBlockIn(ctx, epoch, slot, slot)
	if err != nil {
		return nil, fmt.Errorf("failed to get block %d: %w", slot, err)
	}
	if len(block.Entries) == 0 {
		return nil, fmt.Errorf("block %d has no entries", slot)
	}
	entry, err := epoch.GetEntryByCid(ctx, block.Entries[len(block.Entries)-1].(cidlink.Link).Cid)
	if err != nil {
		return nil, err
	}
	return []byte(entry.Hash), nil
}

func rewardPartition(seed []byte, address solana.PublicKey, partitions uint64) uint64 {
	partition, _ := bits.Mul64(partitions, sipHash13(slices.Concat(seed, address[:])))
	return partition
}

func sipHash13(data []byte) uint64 {
	v0 := uint64(0x736f6d6570736575)
	v1 := uint64(0x646f72616e646f6d)
	v2 := uint64(0x6c7967656e657261)
	v3 := uint64(0x7465646279746573)
	round := func() {
		v0 += v1
		v1 = bits.RotateLeft64(v1, 13) ^ v0
		v0 = bits.RotateLeft64(v0, 32)
		v2 += v3
		v3 = bits.RotateLeft64(v3, 16) ^ v2
		v0 += v3
		v3 = bits.RotateLeft64(v3, 21) ^ v0
		v2 += v1
		v1 = bits.RotateLeft64(v1, 17) ^ v2
		v2 = bits.RotateLeft64(v2, 32)
	}
	tail := uint64(len(data)) << 56
	for ; len(data) >= 8; data = data[8:] {
		word := binary.LittleEndian.Uint64(data)
		v3 ^= word
		round()
		v0 ^= word
	}
	for i, b := range data {
		tail |= uint64(b) << (8 * i)
	}
	v3 ^= tail
	round()
	v0 ^= tail
	v2 ^= 0xff
	round()
	round()
	round()
	return v0 ^ v1 ^ v2 ^ v3
}
