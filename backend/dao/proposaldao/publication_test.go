package proposaldao

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/dynamodb"
	"github.com/aws/aws-sdk-go/service/dynamodb/dynamodbiface"
)

type updateCapture struct {
	dynamodbiface.DynamoDBAPI
	input *dynamodb.UpdateItemInput
	err   error
}

func (m *updateCapture) UpdateItemWithContext(
	_ aws.Context,
	input *dynamodb.UpdateItemInput,
	_ ...request.Option,
) (*dynamodb.UpdateItemOutput, error) {
	m.input = input
	return &dynamodb.UpdateItemOutput{}, m.err
}

func TestMarkPublishedBuildsConditionalTransition(t *testing.T) {
	api := &updateCapture{}
	dao := New(api, "proposals")

	if err := dao.MarkPublished(context.Background(), "proposal-id", "tx-hash", 42); err != nil {
		t.Fatalf("MarkPublished() error = %v", err)
	}
	if api.input == nil {
		t.Fatal("MarkPublished() did not issue an update")
	}
	condition := aws.StringValue(api.input.ConditionExpression)
	if !strings.Contains(condition, "attribute_exists") ||
		!strings.Contains(condition, "attribute_not_exists") ||
		!strings.Contains(condition, " or ") {
		t.Fatalf("condition = %q, want existence, first-publication, and idempotency checks", condition)
	}
	update := aws.StringValue(api.input.UpdateExpression)
	if !strings.HasPrefix(update, "Set ") {
		t.Fatalf("update = %q, want Set expression", update)
	}

	names := map[string]bool{}
	for _, name := range api.input.ExpressionAttributeNames {
		names[aws.StringValue(name)] = true
	}
	for _, name := range []string{
		"proposal_id",
		"is_draft",
		"prop_publication_tx_hash",
		"prop_publication_slot",
		"prop_submitted",
	} {
		if !names[name] {
			t.Fatalf("MarkPublished() expression does not reference %q", name)
		}
	}
}

func TestMarkPublishedReturnsPublicationConflict(t *testing.T) {
	api := &updateCapture{err: awserr.New(
		dynamodb.ErrCodeConditionalCheckFailedException,
		"condition failed",
		nil,
	)}
	dao := New(api, "proposals")

	err := dao.MarkPublished(context.Background(), "proposal-id", "tx-hash", 42)
	if !errors.Is(err, ErrPublicationConflict) {
		t.Fatalf("MarkPublished() error = %v, want ErrPublicationConflict", err)
	}
}

func TestRevertPublicationTreatsConditionMismatchAsNoOp(t *testing.T) {
	api := &updateCapture{err: awserr.New(
		dynamodb.ErrCodeConditionalCheckFailedException,
		"condition failed",
		nil,
	)}
	dao := New(api, "proposals")

	if err := dao.RevertPublication(context.Background(), "proposal-id", "tx-hash", 42); err != nil {
		t.Fatalf("RevertPublication() error = %v, want nil", err)
	}
	if update := aws.StringValue(api.input.UpdateExpression); !strings.Contains(update, "Remove ") {
		t.Fatalf("update = %q, want publication fields removed", update)
	}
	if condition := aws.StringValue(api.input.ConditionExpression); !strings.Contains(condition, " and ") {
		t.Fatalf("condition = %q, want transaction hash and slot checks", condition)
	}
}
