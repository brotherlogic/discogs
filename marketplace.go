package discogs

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	pb "github.com/brotherlogic/discogs/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type CreateSaleResponse struct {
	ListingId int64 `json:"listing_id"`
}

type Price struct {
	Value    float32
	Currency string
}

type GetSaleResponse struct {
	Status          string
	Id              int64
	Release         Release
	Price           Price
	Condition       string
	SleeveCondition string `json:"sleeve_condition"`
	Posted          string `json:"posted"`
}

type Release struct {
	Id int64
}

type InventoryResponse struct {
	Pagination Pagination
	Listings   []GetSaleResponse
}

func convertSaleStatus(status pb.SaleStatus) string {
	switch status {
	case pb.SaleStatus_FOR_SALE:
		return "For Sale"
	case pb.SaleStatus_DRAFT:
		return "Draft"
	case pb.SaleStatus_EXPIRED:
		return "Expired"
	}

	log.Fatalf("Unknown Sale State: %v", status)
	return "unknown"
}

func convertStatus(status string) pb.SaleStatus {
	switch status {
	case "For Sale":
		return pb.SaleStatus_FOR_SALE
	case "Violation":
		return pb.SaleStatus_VIOLATION
	case "Sold":
		return pb.SaleStatus_SOLD
	case "Draft":
		return pb.SaleStatus_DRAFT
	case "Expired":
		return pb.SaleStatus_EXPIRED
	}

	log.Fatalf("Unknown Sale State: %v", status)
	return pb.SaleStatus_UNKNOWN
}

func convertPrice(price Price) *pb.Price {
	return &pb.Price{
		Value:    int32(price.Value * 100),
		Currency: price.Currency,
	}
}

type strpass struct {
	Value string
}

type dsPrice struct {
	Amount   float64 `json:"amount"`
	Value    float64 `json:"value"`
	Currency string  `json:"currency"`
}

type dsStats struct {
	Min    *dsPrice `json:"min"`
	Median *dsPrice `json:"median"`
	Max    *dsPrice `json:"max"`
	Low    *dsPrice `json:"low"`
	High   *dsPrice `json:"high"`
}

type dsReleaseData struct {
	DiscogsId                  int64    `json:"discogsId"`
	Statistics                 *dsStats `json:"statistics"`
	MarketplacePriceStatistics *struct {
		SalesHistory *dsStats `json:"salesHistory"`
	} `json:"marketplacePriceStatistics"`
}

func extractPriceCents(p *dsPrice) int32 {
	if p == nil {
		return 0
	}
	val := p.Amount
	if val == 0 {
		val = p.Value
	}
	if val <= 0 {
		return 0
	}
	return int32(math.Round(val * 100))
}

func parseStatsFromJSON(stats *dsStats, releaseId int64) (*pb.ReleaseStats, error) {
	if stats == nil {
		return nil, status.Errorf(codes.NotFound, "Release %v has no sales price statistics", releaseId)
	}

	low := extractPriceCents(stats.Min)
	if low == 0 {
		low = extractPriceCents(stats.Low)
	}

	median := extractPriceCents(stats.Median)

	high := extractPriceCents(stats.Max)
	if high == 0 {
		high = extractPriceCents(stats.High)
	}

	if low == 0 && median == 0 && high == 0 {
		return nil, status.Errorf(codes.NotFound, "Release %v has no sales price statistics", releaseId)
	}

	if low == 0 && median > 0 {
		low = median
	}
	if high == 0 && median > 0 {
		high = median
	}
	if median == 0 && low > 0 && high > 0 {
		median = int32(math.Round(float64(low+high) / 2.0))
	}

	return &pb.ReleaseStats{
		LowPrice:    low,
		MedianPrice: median,
		HighPrice:   high,
	}, nil
}

func (p *prodClient) GetReleaseStats(ctx context.Context, releaseId int64) (*pb.ReleaseStats, error) {
	url := fmt.Sprintf("https://www.discogs.com/release/%v", releaseId)
	str := &strpass{}
	err := p.makeDiscogsRequest(ctx, "SGET", url, "", "release", str)
	if err != nil {
		return nil, err
	}

	// 1. Try parsing from <script id="dsdata" ...>
	dsMatch := regexp.MustCompile(`<script id="dsdata"[^>]*>(.*?)</script>`).FindStringSubmatch(str.Value)
	if len(dsMatch) > 1 {
		var dsPayload struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(dsMatch[1]), &dsPayload); err == nil && dsPayload.Data != nil {
			targetKey := fmt.Sprintf("Release:{\"discogsId\":%v}", releaseId)
			var rawRel json.RawMessage
			if val, ok := dsPayload.Data[targetKey]; ok {
				rawRel = val
			} else {
				for k, v := range dsPayload.Data {
					if strings.HasPrefix(k, "Release:") {
						rawRel = v
						break
					}
				}
			}

			if rawRel != nil {
				var relData dsReleaseData
				if err := json.Unmarshal(rawRel, &relData); err == nil {
					stats := relData.Statistics
					if stats == nil && relData.MarketplacePriceStatistics != nil {
						stats = relData.MarketplacePriceStatistics.SalesHistory
					}
					return parseStatsFromJSON(stats, releaseId)
				}
			}
		}
	}

	// 2. Try parsing from <script id="__NEXT_DATA__" ...>
	nextMatch := regexp.MustCompile(`<script id="__NEXT_DATA__"[^>]*>(.*?)</script>`).FindStringSubmatch(str.Value)
	if len(nextMatch) > 1 {
		var nextPayload struct {
			Props struct {
				PageProps struct {
					Release *dsReleaseData `json:"release"`
					Stats   *dsStats       `json:"statistics"`
				} `json:"pageProps"`
			} `json:"props"`
		}
		if err := json.Unmarshal([]byte(nextMatch[1]), &nextPayload); err == nil {
			if nextPayload.Props.PageProps.Release != nil {
				stats := nextPayload.Props.PageProps.Release.Statistics
				if stats == nil && nextPayload.Props.PageProps.Release.MarketplacePriceStatistics != nil {
					stats = nextPayload.Props.PageProps.Release.MarketplacePriceStatistics.SalesHistory
				}
				if stats != nil {
					return parseStatsFromJSON(stats, releaseId)
				}
			}
			if nextPayload.Props.PageProps.Stats != nil {
				return parseStatsFromJSON(nextPayload.Props.PageProps.Stats, releaseId)
			}
		}
	}

	// 3. Fallback to legacy regex HTML scraping
	rs := &pb.ReleaseStats{}
	foundAny := false

	results := regexp.MustCompile("Median<!.*?span.*?span>(.*?)<").FindAllStringSubmatch(str.Value, 1)
	if len(results) > 0 && len(results[0]) > 0 {
		strvl := results[0][1]
		if strvl == "--" {
			return nil, status.Errorf(codes.NotFound, "Release %v has no median price", releaseId)
		}
		num, err := strconv.ParseFloat(strvl[1:], 64)
		if err != nil {
			return nil, err
		}
		rs.MedianPrice = int32(math.Round(num * 100))
		foundAny = true
	}

	results = regexp.MustCompile("Low<!.*?span.*?span>(.*?)<").FindAllStringSubmatch(str.Value, 1)
	if len(results) > 0 && len(results[0]) > 0 {
		strvl := results[0][1]
		if strvl == "--" {
			return nil, status.Errorf(codes.NotFound, "Release %v has no low price", releaseId)
		}
		num, err := strconv.ParseFloat(strvl[1:], 64)
		if err != nil {
			return nil, err
		}
		rs.LowPrice = int32(math.Round(num * 100))
		foundAny = true
	}

	results = regexp.MustCompile("High<!.*?span.*?span>(.*?)<").FindAllStringSubmatch(str.Value, 1)
	if len(results) > 0 && len(results[0]) > 0 {
		strvl := results[0][1]
		if strvl == "--" {
			return nil, status.Errorf(codes.NotFound, "Release %v has no high price", releaseId)
		}
		num, err := strconv.ParseFloat(strvl[1:], 64)
		if err != nil {
			return nil, err
		}
		rs.HighPrice = int32(math.Round(num * 100))
		foundAny = true
	}

	if !foundAny {
		return nil, status.Errorf(codes.NotFound, "Release %v has no sales price statistics", releaseId)
	}

	return rs, nil
}


func (p *prodClient) ListSales(ctx context.Context, page int32) ([]*pb.SaleItem, *pb.Pagination, error) {
	cr := &InventoryResponse{}
	err := p.makeDiscogsRequest(
		ctx,
		"GET",
		fmt.Sprintf("/users/%v/inventory?page=%d&per_page=100&sort=listed&sort_order=desc", p.user.GetUsername(), page),
		"",
		"/users/uname/inventory",
		cr,
	)
	if err != nil {
		return nil, nil, err
	}

	var listings []*pb.SaleItem
	for _, listing := range cr.Listings {
		listings = append(listings, &pb.SaleItem{
			ReleaseId:       listing.Release.Id,
			Status:          convertStatus(listing.Status),
			SaleId:          listing.Id,
			Price:           convertPrice(listing.Price),
			Condition:       listing.Condition,
			SleeveCondition: listing.SleeveCondition,
			Posted:          parseTimeNano(listing.Posted),
		})
	}

	return listings, &pb.Pagination{Page: int32(cr.Pagination.Page), Pages: int32(cr.Pagination.Pages)}, nil
}

type OrderItemResponse struct {
	Id              int64   `json:"id"`
	Release         Release `json:"release"`
	Price           Price   `json:"price"`
	MediaCondition  string  `json:"media_condition"`
	Condition       string  `json:"condition"`
	SleeveCondition string  `json:"sleeve_condition"`
}

type OrderResponse struct {
	Id           string              `json:"id"`
	Status       string              `json:"status"`
	Created      string              `json:"created"`
	LastActivity string              `json:"last_activity"`
	Total        Price               `json:"total"`
	Items        []OrderItemResponse `json:"items"`
}

type OrdersResponse struct {
	Pagination Pagination      `json:"pagination"`
	Orders     []OrderResponse `json:"orders"`
}

func parseTime(tstr string) int64 {
	if tstr == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, tstr)
	if err != nil {
		return 0
	}
	return t.Unix()
}

func parseTimeNano(tstr string) int64 {
	if tstr == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, tstr)
	if err != nil {
		return 0
	}
	return t.UnixNano()
}

func convertOrder(o *OrderResponse) *pb.Order {
	var items []*pb.OrderItem
	for _, item := range o.Items {
		cond := item.MediaCondition
		if cond == "" {
			cond = item.Condition
		}
		items = append(items, &pb.OrderItem{
			Id:              item.Id,
			ReleaseId:       item.Release.Id,
			Price:           convertPrice(item.Price),
			Condition:       cond,
			SleeveCondition: item.SleeveCondition,
		})
	}

	return &pb.Order{
		Id:           o.Id,
		Status:       o.Status,
		Created:      parseTime(o.Created),
		LastActivity: parseTime(o.LastActivity),
		Total:        convertPrice(o.Total),
		Items:        items,
	}
}

func (p *prodClient) GetOrder(ctx context.Context, orderId string) (*pb.Order, error) {
	gsURL := fmt.Sprintf("/marketplace/orders/%v", orderId)

	gsr := &OrderResponse{}
	err := p.makeDiscogsRequest(
		ctx,
		"GET",
		gsURL,
		"",
		"/marketplace/orders/oid",
		gsr,
	)

	if err != nil {
		return nil, err
	}

	return convertOrder(gsr), nil
}

func (p *prodClient) ListOrders(ctx context.Context, createdAfter time.Time, page int32) ([]*pb.Order, *pb.Pagination, error) {
	var endpoint string
	if !createdAfter.IsZero() {
		endpoint = fmt.Sprintf("/marketplace/orders?created_after=%v&page=%d&per_page=100&sort=created&sort_order=desc", createdAfter.UTC().Format(time.RFC3339), page)
	} else {
		endpoint = fmt.Sprintf("/marketplace/orders?page=%d&per_page=100&sort=created&sort_order=desc", page)
	}

	resp := &OrdersResponse{}
	err := p.makeDiscogsRequest(
		ctx,
		"GET",
		endpoint,
		"",
		"/marketplace/orders",
		resp,
	)
	if err != nil {
		return nil, nil, err
	}

	var orders []*pb.Order
	for _, o := range resp.Orders {
		orders = append(orders, convertOrder(&o))
	}

	return orders, &pb.Pagination{Page: int32(resp.Pagination.Page), Pages: int32(resp.Pagination.Pages)}, nil
}

func (p *prodClient) GetSale(ctx context.Context, saleId int64) (*pb.SaleItem, error) {
	gsURL := fmt.Sprintf("/marketplace/listings/%v", saleId)

	gsr := &GetSaleResponse{}
	err := p.makeDiscogsRequest(
		ctx,
		"GET",
		gsURL,
		"",
		"/marketplace/listings/sid",
		gsr,
	)
	if err != nil {
		return nil, err
	}

	return &pb.SaleItem{
		Status:          convertStatus(gsr.Status),
		ReleaseId:       (gsr.Release.Id),
		Condition:       gsr.Condition,
		SleeveCondition: gsr.SleeveCondition,
		Posted:          parseTimeNano(gsr.Posted),
	}, nil
}

func (p *prodClient) CreateSale(ctx context.Context, params *pb.SaleParams) (int64, error) {
	csURL := fmt.Sprintf("/marketplace/listings")

	// Validate the sale parameters
	if params.ReleaseId == 0 {
		return 0, status.Errorf(codes.InvalidArgument, "No release ID provided")
	}
	if params.Condition == "" {
		return 0, status.Errorf(codes.InvalidArgument, "No condition provided")
	}
	if params.Price == 0 {
		return 0, status.Errorf(codes.InvalidArgument, "No price provided")
	}
	if params.Status == "" {
		return 0, status.Errorf(codes.InvalidArgument, "No status provided")
	}

	if params.Status != "For Sale" && params.Status != "Draft" {
		return 0, status.Errorf(codes.InvalidArgument, "Invalid status provided: %v", params.Status)
	}

	v, err := json.Marshal(params)
	if err != nil {
		return -1, err
	}

	csr := &CreateSaleResponse{}
	log.Printf("%v", string(v))
	err = p.makeDiscogsRequest(
		ctx,
		"POST",
		csURL,
		string(v),
		"/marketplace/listings",
		csr)
	if err != nil {
		return -1, err
	}

	return csr.ListingId, nil
}

func (p *prodClient) UpdateSale(ctx context.Context, saleId int64, releaseId int64, condition string, newPrice int32) error {
	csURL := fmt.Sprintf("/marketplace/listings/%v", saleId)

	data := &pb.SaleParams{
		Price:     float32(newPrice) / 100,
		ReleaseId: releaseId,
		Condition: condition,
		Status:    "For Sale", // Assumed that sale updates are for sale items
	}
	v, err := json.Marshal(data)
	if err != nil {
		return err
	}

	csr := &CreateSaleResponse{}
	log.Printf("%v", string(v))
	err = p.makeDiscogsRequest(ctx, "POST", csURL, string(v), "/marketplace/listings/sid", csr)
	if err != nil {
		return err
	}

	return nil
}

func (p *prodClient) UpdateSaleState(ctx context.Context, saleId int64, releaseId int64, condition string, saleState pb.SaleStatus) error {
	csURL := fmt.Sprintf("/marketplace/listings/%v", saleId)

	data := &pb.SaleParams{
		Status:    convertSaleStatus(saleState),
		ReleaseId: releaseId,
		Condition: condition,
	}
	v, err := json.Marshal(data)
	if err != nil {
		return err
	}

	csr := &CreateSaleResponse{}
	log.Printf("%v", string(v))
	err = p.makeDiscogsRequest(ctx, "POST", csURL, string(v), "/marketplace/listings/sid", csr)
	if err != nil {
		return err
	}

	return nil
}

type DiscogsPrice struct {
	Currency string  `json:"currency"`
	Value    float32 `json:"value"`
}

type SaleStatsResponse struct {
	VG  DiscogsPrice `json:"Very Good (VG)"`
	M   DiscogsPrice `json:"Mint (M)"`
	NM  DiscogsPrice `json: "Near Mint (NM or M-)"`
	VGP DiscogsPrice `json: "Very Good Plus (VG+)"`
	GP  DiscogsPrice `json: "Good Plus (G+)"`
	G   DiscogsPrice `json: "Good (G)"`
	F   DiscogsPrice `json: "Fair (F)"`
	P   DiscogsPrice `json: "Poor (P)"`
}

func (p *prodClient) GetSaleStats(ctx context.Context, releaseId int64) (*pb.SaleStats, error) {
	csURL := fmt.Sprintf("/marketplace/price_suggestions/%v", releaseId)
	ssr := &SaleStatsResponse{}
	err := p.makeDiscogsRequest(ctx, "GET", csURL, "", "/marketplace/price_suggestions/rid", ssr)
	if err != nil {
		return nil, err
	}

	return &pb.SaleStats{
		VgPrice:     ssr.VG.Value,
		MPrice:      ssr.M.Value,
		NmPrice:     ssr.NM.Value,
		VgplusPrice: ssr.VG.Value,
		GplusPrice:  ssr.GP.Value,
		GPrice:      ssr.G.Value,
		FPrice:      ssr.F.Value,
		PPrice:      ssr.P.Value,
	}, nil
}
