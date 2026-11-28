package managed

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/dashpay/dash-network-go/internal/journal"
)

// claimTable is one journal item whose claim is written and then answered
// with something the runner cannot use.
type claimTable struct {
	journal.API
	item        map[string]types.AttributeValue
	answer      func(map[string]types.AttributeValue) *dynamodb.UpdateItemOutput
	keepClaimed bool
}

func (c *claimTable) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: maps.Clone(c.item)}, nil
}
func (c *claimTable) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return nil, &types.ConditionalCheckFailedException{}
}
func (c *claimTable) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	owner := in.ExpressionAttributeValues[":owner"]
	if strings.HasPrefix(aws.ToString(in.UpdateExpression), "REMOVE") {
		if c.keepClaimed {
			return nil, errors.New("journal unreachable")
		}
		if value(c.item, "Owner") != owner.(*types.AttributeValueMemberS).Value {
			return nil, &types.ConditionalCheckFailedException{}
		}
		delete(c.item, "Owner")
		return &dynamodb.UpdateItemOutput{}, nil
	}
	if _, claimed := c.item["Owner"]; claimed {
		return nil, &types.ConditionalCheckFailedException{}
	}
	c.item["Owner"] = owner
	return c.answer(maps.Clone(c.item)), nil
}

// A runner that is refused its claim does not know it holds one and never
// releases it. If the claim was written, Acquire gives it back itself.
func TestAcquireGivesBackAClaimItCannotUse(t *testing.T) {
	s, _, _, _ := setup(t)
	f := s.Fleet
	record := Record{FleetID: f.Authority(), SnapshotID: s.ID, Phase: "enrolled", Enrolled: map[string]bool{}}
	data, _ := json.Marshal(record)
	fresh := func() *claimTable {
		item := key(f)
		item["Kind"], item["FleetID"], item["Data"], item["Revision"] = str("ExistingNetwork"), str(f.Authority()), str(string(data)), num(0)
		return &claimTable{item: item}
	}
	for name, answer := range map[string]func(map[string]types.AttributeValue) *dynamodb.UpdateItemOutput{
		"no answer": func(map[string]types.AttributeValue) *dynamodb.UpdateItemOutput { return nil },
		"an item that does not decode": func(item map[string]types.AttributeValue) *dynamodb.UpdateItemOutput {
			item["Revision"] = num(7)
			return &dynamodb.UpdateItemOutput{Attributes: item}
		},
	} {
		table := fresh()
		table.answer = answer
		if _, err := (Dynamo{Client: table, Table: f.StateTable}).Acquire(context.Background(), f, s, "runner-1"); err == nil {
			t.Fatal(name, "accepted")
		}
		if owner := value(table.item, "Owner"); owner != "" {
			t.Fatal(name, "left the network claimed by", owner)
		}
		// The next runner is not locked out.
		table.answer = func(item map[string]types.AttributeValue) *dynamodb.UpdateItemOutput {
			return &dynamodb.UpdateItemOutput{Attributes: item}
		}
		if _, err := (Dynamo{Client: table, Table: f.StateTable}).Acquire(context.Background(), f, s, "runner-2"); err != nil || value(table.item, "Owner") != "runner-2" {
			t.Fatal(name, err)
		}
	}
	// A claim that could not be given back is named, for managed-unlock.
	table := fresh()
	table.answer, table.keepClaimed = func(map[string]types.AttributeValue) *dynamodb.UpdateItemOutput { return nil }, true
	if _, err := (Dynamo{Client: table, Table: f.StateTable}).Acquire(context.Background(), f, s, "runner-1"); err == nil || !strings.Contains(err.Error(), "runner claim runner-1 remains") {
		t.Fatal(err)
	}
}
