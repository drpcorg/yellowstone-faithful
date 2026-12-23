package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/gagliardetto/solana-go"
	"github.com/rpcpool/yellowstone-faithful/third_party/solana_proto/confirmed_block"
	"github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"
)

func TestRewardPartition(t *testing.T) {
	tests := []struct {
		name              string
		previousBlockhash string
		partitions        uint64
		address           string
		expected          uint64
	}{
		{
			name:              "mainnet epoch 706, rewarded in block 305424200",
			previousBlockhash: "4cNsubWyvMxBBec82mhXQnCr9qGgAesnf1y7Ctvdv2pY",
			partitions:        314,
			address:           "139kEEXiy3Agot7kiJiaimL8b3y9RPQBgw183FANQ622",
			expected:          180,
		},
		{
			name:              "mainnet epoch 1109, rewarded in block 479520001",
			previousBlockhash: "Ha1E2gTUm9tKFLjxZbQjc7r7yBFGBzmM5hp8Bn6tQF54",
			partitions:        520,
			address:           "12QXc5deKs4wpQJNjtMHeyCHvZ4BMD2DHzwcpHtXk6Dq",
			expected:          0,
		},
		{
			name:              "mainnet epoch 1109, rewarded in block 479520050",
			previousBlockhash: "Ha1E2gTUm9tKFLjxZbQjc7r7yBFGBzmM5hp8Bn6tQF54",
			partitions:        520,
			address:           "12meEcrfzzg31Wrpup2c7fzGUvAGmifpXV4r66hkiuFk",
			expected:          49,
		},
		{
			name:              "mainnet epoch 1109, rewarded in block 479520300",
			previousBlockhash: "Ha1E2gTUm9tKFLjxZbQjc7r7yBFGBzmM5hp8Bn6tQF54",
			partitions:        520,
			address:           "132m3C5ygTnq4FzsNiQMDdhprGf2anjMrzbW6sPYs4ng",
			expected:          295,
		},
		{
			name:              "mainnet epoch 1121, rewarded in block 484704115",
			previousBlockhash: "Eo6WZiUBFSuvWfrG9NvGZDBsb9EYHKTm8GgQDqjJVHod",
			partitions:        513,
			address:           "12QXc5deKs4wpQJNjtMHeyCHvZ4BMD2DHzwcpHtXk6Dq",
			expected:          114,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seed := solana.MustHashFromBase58(tt.previousBlockhash)
			address := solana.MustPublicKeyFromBase58(tt.address)
			require.Equal(t, tt.expected, rewardPartition(seed[:], address, tt.partitions))
		})
	}
}

func TestParseGetInflationRewardRequest(t *testing.T) {
	address := "12QXc5deKs4wpQJNjtMHeyCHvZ4BMD2DHzwcpHtXk6Dq"
	parse := func(params string) ([]solana.PublicKey, *uint64, error) {
		raw := json.RawMessage(params)
		return parseGetInflationRewardRequest(&raw)
	}

	addresses, epoch, err := parse(`[["` + address + `"],{"epoch":1109,"commitment":"finalized"}]`)
	require.NoError(t, err)
	require.Equal(t, []solana.PublicKey{solana.MustPublicKeyFromBase58(address)}, addresses)
	require.Equal(t, uint64(1109), *epoch)

	addresses, epoch, err = parse(`[[],null]`)
	require.NoError(t, err)
	require.Empty(t, addresses)
	require.Nil(t, epoch)

	_, _, err = parseGetInflationRewardRequest(nil)
	require.Error(t, err)

	rejected := map[string]string{
		`[["` + strings.Repeat(address+`","`, 32) + address + `"]]`: "Too many inputs provided; max 32",
		`[["not base58!"]]`:                      "Invalid param: Invalid",
		`[["1111"]]`:                             "Invalid param: WrongSize",
		`[]`:                                     "Invalid params",
		`[null]`:                                 "Invalid params",
		`[[1]]`:                                  "Invalid params",
		`[["` + address + `"],{"epoch":-1}]`:     "Invalid params",
		`[["` + address + `"],{"epoch":1},true]`: "Invalid params",
	}
	for params, message := range rejected {
		_, _, err := parse(params)
		var rpcErr *jsonrpc2.Error
		require.ErrorAs(t, err, &rpcErr, params)
		require.Equal(t, int64(jsonrpc2.CodeInvalidParams), rpcErr.Code, params)
		require.Equal(t, message, rpcErr.Message, params)
	}
}

func TestCollectInflationRewards(t *testing.T) {
	rewards := &confirmed_block.Rewards{Rewards: []*confirmed_block.Reward{
		{Pubkey: "vote", Lamports: 10, PostBalance: 100, RewardType: confirmed_block.RewardType_Voting, Commission: "7", CommissionBps: "700"},
		{Pubkey: "stake", Lamports: -5, PostBalance: 50, RewardType: confirmed_block.RewardType_Staking},
		{Pubkey: "closed", Lamports: 3, RewardType: confirmed_block.RewardType_DeactivatedStake},
		{Pubkey: "vote", Lamports: 99, RewardType: confirmed_block.RewardType_Fee},
		{Pubkey: "stranger", Lamports: 1, RewardType: confirmed_block.RewardType_Staking},
	}}
	wanted := []string{"vote", "stake", "closed"}
	commission, commissionBps := uint8(7), uint16(700)
	vote := &inflationReward{Epoch: 9, EffectiveSlot: 1000, Amount: 10, PostBalance: 100, Commission: &commission, CommissionBps: &commissionBps}

	partitionedBoundary := map[string]*inflationReward{}
	collectInflationRewards(partitionedBoundary, rewards, 9, 1000, wanted, true, false)
	require.Equal(t, map[string]*inflationReward{"vote": vote}, partitionedBoundary)

	partition := map[string]*inflationReward{}
	collectInflationRewards(partition, rewards, 9, 1001, wanted, false, true)
	require.Equal(t, map[string]*inflationReward{
		"stake":  {Epoch: 9, EffectiveSlot: 1001, Amount: 5, PostBalance: 50},
		"closed": {Epoch: 9, EffectiveSlot: 1001, Amount: 3},
	}, partition)

	encoded, err := json.Marshal([]*inflationReward{vote, partition["stake"], nil})
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"epoch":9,"effectiveSlot":1000,"amount":10,"postBalance":100,"commission":7,"commissionBps":700},
		{"epoch":9,"effectiveSlot":1001,"amount":5,"postBalance":50,"commission":null},
		null
	]`, string(encoded))
}
