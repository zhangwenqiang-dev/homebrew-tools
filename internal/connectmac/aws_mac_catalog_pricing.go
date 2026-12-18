package connectmac

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

type macHostPriceProduct struct {
	Product struct {
		Family     string            `json:"productFamily"`
		Attributes map[string]string `json:"attributes"`
	} `json:"product"`
	Terms struct {
		OnDemand map[string]struct {
			Dimensions map[string]struct {
				Unit       string            `json:"unit"`
				BeginRange string            `json:"beginRange"`
				EndRange   string            `json:"endRange"`
				Price      map[string]string `json:"pricePerUnit"`
			} `json:"priceDimensions"`
		} `json:"OnDemand"`
	} `json:"terms"`
}

func (p macHostPriceProduct) hourlyPrice(region string) (string, float64, error) {
	a := p.Product.Attributes
	instanceType := a["instanceType"] + ".metal"
	if p.Product.Family != "Dedicated Host" || a["tenancy"] != "Host" ||
		a["regionCode"] != region || !SupportedMacInstanceTypes[instanceType] {
		return "", 0, nil
	}
	var hourly float64
	for _, term := range p.Terms.OnDemand {
		for _, dimension := range term.Dimensions {
			if dimension.Unit != "Hrs" || dimension.BeginRange != "0" || dimension.EndRange != "Inf" {
				continue
			}
			price, err := strconv.ParseFloat(dimension.Price["USD"], 64)
			if err != nil || price <= 0 || math.IsNaN(price) || math.IsInf(price, 0) {
				return "", 0, fmt.Errorf("invalid USD hourly Dedicated Host rate for %s", instanceType)
			}
			if hourly != 0 && hourly != price {
				return "", 0, fmt.Errorf("conflicting hourly Dedicated Host rates for %s", instanceType)
			}
			hourly = price
		}
	}
	return instanceType, hourly, nil
}

func fetchMacHostPrices(ctx context.Context, cfg aws.Config, region string) (map[string]float64, error) {
	const pricingRegion = "us-east-1"
	const endpoint = "https://api.pricing.us-east-1.amazonaws.com/"
	families := make([]string, 0, len(SupportedMacInstanceTypes))
	for instanceType := range SupportedMacInstanceTypes {
		families = append(families, strings.TrimSuffix(instanceType, ".metal"))
	}
	token := ""
	prices := make(map[string]float64)
	for {
		input := map[string]interface{}{
			"ServiceCode": "AmazonEC2", "MaxResults": 100,
			"Filters": []map[string]string{
				{"Type": "TERM_MATCH", "Field": "regionCode", "Value": region},
				{"Type": "TERM_MATCH", "Field": "productFamily", "Value": "Dedicated Host"},
				{"Type": "ANY_OF", "Field": "instanceType", "Value": strings.Join(families, ",")},
			},
		}
		if token != "" {
			input["NextToken"] = token
		}
		body, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", "AWSPriceListService.GetProducts")
		credentials, err := cfg.Credentials.Retrieve(ctx)
		if err != nil {
			return nil, err
		}
		hash := sha256.Sum256(body)
		if err := v4.NewSigner().SignHTTP(ctx, credentials, req, hex.EncodeToString(hash[:]), "pricing", pricingRegion, time.Now()); err != nil {
			return nil, err
		}
		httpClient := cfg.HTTPClient
		if httpClient == nil {
			httpClient = http.DefaultClient
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		var page struct {
			PriceList []string
			NextToken string
			Message   string
		}
		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&page)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("AWS Price List GetProducts HTTP %d: %s", resp.StatusCode, page.Message)
		}
		if decodeErr != nil {
			return nil, decodeErr
		}
		for _, raw := range page.PriceList {
			var product macHostPriceProduct
			if err := json.Unmarshal([]byte(raw), &product); err != nil {
				return nil, err
			}
			instanceType, price, err := product.hourlyPrice(region)
			if err != nil {
				return nil, err
			}
			if price == 0 {
				continue
			}
			if existing := prices[instanceType]; existing != 0 && existing != price {
				return nil, fmt.Errorf("multiple hourly prices for %s in %s", instanceType, region)
			}
			prices[instanceType] = price
		}
		if page.NextToken == "" {
			return prices, nil
		}
		if page.NextToken == token {
			return nil, fmt.Errorf("AWS Price List repeated the pagination token")
		}
		token = page.NextToken
	}
}
