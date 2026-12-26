package commitlog

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"google.golang.org/protobuf/proto"

	pb "tandem/gen"
)

// Dynamo keeps one item per entry: hash key ws, range key seq.
type Dynamo struct {
	client    *dynamodb.Client
	table, ws string
}

// NewDynamo connects. A non-empty endpoint means DynamoDB Local, and only then
// is the table created; a real table is provisioned by whoever deploys.
func NewDynamo(ctx context.Context, endpoint, table, workspace string) (*Dynamo, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	client := dynamodb.NewFromConfig(cfg, func(o *dynamodb.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})
	d := &Dynamo{client, table, workspace}
	if endpoint != "" {
		err = d.createTable(ctx)
	}
	return d, err
}

func (d *Dynamo) createTable(ctx context.Context) error {
	_, err := d.client.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:   &d.table,
		BillingMode: types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{
			{AttributeName: aws.String("ws"), AttributeType: types.ScalarAttributeTypeS},
			{AttributeName: aws.String("seq"), AttributeType: types.ScalarAttributeTypeN},
		},
		KeySchema: []types.KeySchemaElement{
			{AttributeName: aws.String("ws"), KeyType: types.KeyTypeHash},
			{AttributeName: aws.String("seq"), KeyType: types.KeyTypeRange},
		},
	})
	var exists *types.ResourceInUseException
	if err != nil && !errors.As(err, &exists) {
		return err
	}
	return dynamodb.NewTableExistsWaiter(d.client).Wait(ctx,
		&dynamodb.DescribeTableInput{TableName: &d.table}, 30*time.Second)
}

func (d *Dynamo) Append(ctx context.Context, e *pb.Entry) error {
	body, err := proto.Marshal(e)
	if err != nil {
		return err
	}
	_, err = d.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: &d.table,
		Item: map[string]types.AttributeValue{
			"ws":    &types.AttributeValueMemberS{Value: d.ws},
			"seq":   &types.AttributeValueMemberN{Value: strconv.FormatInt(e.Seq, 10)},
			"entry": &types.AttributeValueMemberB{Value: body},
		},
		ConditionExpression:      aws.String("attribute_not_exists(#s)"),
		ExpressionAttributeNames: map[string]string{"#s": "seq"},
	})
	var taken *types.ConditionalCheckFailedException
	if errors.As(err, &taken) {
		return ErrConflict
	}
	return err
}

func (d *Dynamo) Read(ctx context.Context, after int64) ([]*pb.Entry, error) {
	pages := dynamodb.NewQueryPaginator(d.client, &dynamodb.QueryInput{
		TableName:                &d.table,
		ConsistentRead:           aws.Bool(true),
		KeyConditionExpression:   aws.String("ws = :w AND #s > :a"),
		ExpressionAttributeNames: map[string]string{"#s": "seq"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":w": &types.AttributeValueMemberS{Value: d.ws},
			":a": &types.AttributeValueMemberN{Value: strconv.FormatInt(after, 10)},
		},
	})
	var out []*pb.Entry
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			body, ok := item["entry"].(*types.AttributeValueMemberB)
			if !ok {
				return nil, errors.New("log item without an entry")
			}
			e := &pb.Entry{}
			if err := proto.Unmarshal(body.Value, e); err != nil {
				return nil, err
			}
			out = append(out, e)
		}
	}
	return out, nil
}
