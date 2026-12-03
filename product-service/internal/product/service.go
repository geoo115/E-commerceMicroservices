// Package product implements the product-service gRPC API (the catalog).
package product

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/geoo115/E-commerceMicroservices/pkg/cache"
	"github.com/geoo115/E-commerceMicroservices/pkg/events"
	"github.com/geoo115/E-commerceMicroservices/pkg/grpcx"
	"github.com/geoo115/E-commerceMicroservices/pkg/paging"
	productv1 "github.com/geoo115/E-commerceMicroservices/pkg/pb/product/v1"
)

const (
	productCacheTTL     = 5 * time.Minute
	productListCacheTTL = 15 * time.Second
)

// Service implements productv1.ProductServiceServer.
type Service struct {
	productv1.UnimplementedProductServiceServer

	db    *gorm.DB
	cache cache.Cache
	log   *slog.Logger
	sf    singleflight.Group
}

// NewService returns a product Service.
func NewService(db *gorm.DB, c cache.Cache, log *slog.Logger) *Service {
	return &Service{db: db, cache: c, log: log}
}

func productKey(id uint64) string { return "product:" + strconv.FormatUint(id, 10) }

func listProductsKey(catID uint64, page, limit int) string {
	return fmt.Sprintf("products:list:c%d:p%d:s%d", catID, page, limit)
}

func (s *Service) invalidateListCache(ctx context.Context) {
	s.cache.Delete(ctx,
		listProductsKey(0, 0, 20),
		listProductsKey(0, 1, 20),
	)
}

// CreateCategory adds a category.
func (s *Service) CreateCategory(ctx context.Context, req *productv1.CreateCategoryRequest) (*productv1.CreateCategoryResponse, error) {
	name := strings.TrimSpace(req.GetName())
	if name == "" || len(name) > 64 {
		return nil, status.Error(codes.InvalidArgument, "name must be 1-64 characters")
	}
	c := Category{Name: name}
	if err := s.db.WithContext(ctx).Create(&c).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return nil, status.Error(codes.AlreadyExists, "category already exists")
		}
		return nil, grpcx.Internal(ctx, s.log, "create category", err)
	}
	return &productv1.CreateCategoryResponse{Category: categoryToProto(c)}, nil
}

// ListCategories returns all categories.
func (s *Service) ListCategories(ctx context.Context, _ *productv1.ListCategoriesRequest) (*productv1.ListCategoriesResponse, error) {
	var cats []Category
	if err := s.db.WithContext(ctx).Order("name").Find(&cats).Error; err != nil {
		return nil, grpcx.Internal(ctx, s.log, "list categories", err)
	}
	out := make([]*productv1.Category, len(cats))
	for i, c := range cats {
		out[i] = categoryToProto(c)
	}
	return &productv1.ListCategoriesResponse{Categories: out}, nil
}

// CreateProduct adds a product and emits product.created so that
// inventory-service can initialise its stock.
func (s *Service) CreateProduct(ctx context.Context, req *productv1.CreateProductRequest) (*productv1.CreateProductResponse, error) {
	if err := validateProduct(req.GetName(), req.GetPriceCents()); err != nil {
		return nil, err
	}
	if req.GetInitialStock() < 0 {
		return nil, status.Error(codes.InvalidArgument, "initial_stock must not be negative")
	}

	p := Product{
		Name:        strings.TrimSpace(req.GetName()),
		Description: req.GetDescription(),
		PriceCents:  req.GetPriceCents(),
		CategoryID:  req.GetCategoryId(),
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&p.Category, req.GetCategoryId()).Error; err != nil {
			return err
		}
		if err := tx.Create(&p).Error; err != nil {
			return err
		}
		ev, err := events.New(events.ProductCreated, events.ProductCreatedData{
			ProductID:    p.ID,
			InitialStock: req.GetInitialStock(),
		})
		if err != nil {
			return err
		}
		return events.Enqueue(tx, events.TopicProducts, strconv.FormatUint(p.ID, 10), ev)
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, status.Error(codes.InvalidArgument, "category does not exist")
	}
	if err != nil {
		return nil, grpcx.Internal(ctx, s.log, "create product", err)
	}
	s.invalidateListCache(ctx)
	return &productv1.CreateProductResponse{Product: productToProto(p)}, nil
}

// GetProduct returns a product, served from Redis when cached (cache-aside),
// using singleflight on cache misses to prevent Cache Stampedes.
func (s *Service) GetProduct(ctx context.Context, req *productv1.GetProductRequest) (*productv1.GetProductResponse, error) {
	key := productKey(req.GetId())
	if b, ok := s.cache.Get(ctx, key); ok {
		var cached productv1.Product
		if proto.Unmarshal(b, &cached) == nil {
			return &productv1.GetProductResponse{Product: &cached}, nil
		}
	}

	v, err, _ := s.sf.Do(key, func() (any, error) {
		var p Product
		err := s.db.WithContext(ctx).Preload("Category").First(&p, req.GetId()).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, status.Error(codes.NotFound, "product not found")
		}
		if err != nil {
			return nil, grpcx.Internal(ctx, s.log, "get product", err)
		}
		out := productToProto(p)
		if b, err := proto.Marshal(out); err == nil {
			s.cache.Set(ctx, key, b, productCacheTTL)
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	return &productv1.GetProductResponse{Product: v.(*productv1.Product)}, nil
}

// BatchGetProducts returns the requested products, failing if any is missing.
func (s *Service) BatchGetProducts(ctx context.Context, req *productv1.BatchGetProductsRequest) (*productv1.BatchGetProductsResponse, error) {
	ids := uniqueIDs(req.GetIds())
	if len(ids) == 0 {
		return &productv1.BatchGetProductsResponse{}, nil
	}
	if len(ids) > 100 {
		return nil, status.Error(codes.InvalidArgument, "at most 100 ids per request")
	}

	var products []Product
	if err := s.db.WithContext(ctx).Preload("Category").Where("id IN ?", ids).Find(&products).Error; err != nil {
		return nil, grpcx.Internal(ctx, s.log, "batch get products", err)
	}
	if len(products) != len(ids) {
		found := make(map[uint64]bool, len(products))
		for _, p := range products {
			found[p.ID] = true
		}
		for _, id := range ids {
			if !found[id] {
				return nil, status.Errorf(codes.NotFound, "product %d not found", id)
			}
		}
	}

	out := make([]*productv1.Product, len(products))
	for i, p := range products {
		out[i] = productToProto(p)
	}
	return &productv1.BatchGetProductsResponse{Products: out}, nil
}

// ListProducts returns a page of products, optionally filtered by name and category.
// Uses a single raw SQL LEFT JOIN + COUNT(*) OVER() query (avoiding GORM's 3-query
// Count+Find+Preload reflection overhead) with Redis cache + singleflight for hot pages.
func (s *Service) ListProducts(ctx context.Context, req *productv1.ListProductsRequest) (*productv1.ListProductsResponse, error) {
	query := strings.TrimSpace(req.GetQuery())
	catID := req.GetCategoryId()
	limit, offset := paging.Normalize(req.GetPage(), req.GetPageSize())

	cacheable := query == ""
	cacheKey := listProductsKey(catID, int(req.GetPage()), limit)
	if cacheable {
		if b, ok := s.cache.Get(ctx, cacheKey); ok {
			var cached productv1.ListProductsResponse
			if proto.Unmarshal(b, &cached) == nil {
				return &cached, nil
			}
		}
	}

	sfKey := cacheKey
	if !cacheable {
		sfKey = fmt.Sprintf("search:%s:c%d:p%d:s%d", query, catID, req.GetPage(), limit)
	}

	v, err, _ := s.sf.Do(sfKey, func() (any, error) {
		sqlDB, err := s.db.DB()
		if err != nil {
			return nil, grpcx.Internal(ctx, s.log, "sql db handle", err)
		}

		var where []string
		var args []any
		where = append(where, "p.deleted_at IS NULL")
		if query != "" {
			args = append(args, "%"+escapeLike(query)+"%")
			where = append(where, fmt.Sprintf("p.name ILIKE $%d", len(args)))
		}
		if catID != 0 {
			args = append(args, catID)
			where = append(where, fmt.Sprintf("p.category_id = $%d", len(args)))
		}
		args = append(args, limit, offset)
		rawSQL := fmt.Sprintf(`
			SELECT p.id, p.name, p.description, p.price_cents,
			       p.category_id, COALESCE(c.name, ''),
			       p.rating_count, p.rating_sum,
			       COUNT(*) OVER() AS total_count
			FROM products p
			LEFT JOIN categories c ON c.id = p.category_id
			WHERE %s
			ORDER BY p.id
			LIMIT $%d OFFSET $%d
		`, strings.Join(where, " AND "), len(args)-1, len(args))

		rows, err := sqlDB.QueryContext(ctx, rawSQL, args...)
		if err != nil {
			return nil, grpcx.Internal(ctx, s.log, "list products", err)
		}
		defer rows.Close()

		out := make([]*productv1.Product, 0, limit)
		var total int64
		for rows.Next() {
			var (
				p       Product
				catName sql.NullString
			)
			if err := rows.Scan(
				&p.ID, &p.Name, &p.Description, &p.PriceCents,
				&p.CategoryID, &catName,
				&p.RatingCount, &p.RatingSum,
				&total,
			); err != nil {
				return nil, grpcx.Internal(ctx, s.log, "scan product", err)
			}
			p.Category = Category{ID: p.CategoryID, Name: catName.String}
			out = append(out, productToProto(p))
		}
		if err := rows.Err(); err != nil {
			return nil, grpcx.Internal(ctx, s.log, "iterate products", err)
		}

		// When offset > 0 yields 0 rows, fall back to a fast COUNT(*) if needed.
		if len(out) == 0 && offset > 0 {
			countSQL := fmt.Sprintf("SELECT COUNT(*) FROM products p WHERE %s", strings.Join(where, " AND "))
			if err := sqlDB.QueryRowContext(ctx, countSQL, args[:len(args)-2]...).Scan(&total); err != nil {
				return nil, grpcx.Internal(ctx, s.log, "count products", err)
			}
		}

		resp := &productv1.ListProductsResponse{Products: out, Total: total}
		if cacheable {
			if b, err := proto.Marshal(resp); err == nil {
				s.cache.Set(ctx, cacheKey, b, productListCacheTTL)
			}
		}
		return resp, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*productv1.ListProductsResponse), nil
}

// UpdateProduct replaces a product's editable fields.
func (s *Service) UpdateProduct(ctx context.Context, req *productv1.UpdateProductRequest) (*productv1.UpdateProductResponse, error) {
	if err := validateProduct(req.GetName(), req.GetPriceCents()); err != nil {
		return nil, err
	}

	var p Product
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&p, req.GetId()).Error; err != nil {
			return status.Error(codes.NotFound, "product not found")
		}
		if err := tx.First(&p.Category, req.GetCategoryId()).Error; err != nil {
			return status.Error(codes.InvalidArgument, "category does not exist")
		}
		p.Name = strings.TrimSpace(req.GetName())
		p.Description = req.GetDescription()
		p.PriceCents = req.GetPriceCents()
		p.CategoryID = req.GetCategoryId()
		return tx.Save(&p).Error
	})
	if _, ok := status.FromError(err); ok && err != nil {
		return nil, err
	}
	if err != nil {
		return nil, grpcx.Internal(ctx, s.log, "update product", err)
	}

	s.cache.Delete(ctx, productKey(p.ID))
	s.invalidateListCache(ctx)
	return &productv1.UpdateProductResponse{Product: productToProto(p)}, nil
}

// DeleteProduct soft-deletes a product so existing orders keep their history.
func (s *Service) DeleteProduct(ctx context.Context, req *productv1.DeleteProductRequest) (*productv1.DeleteProductResponse, error) {
	res := s.db.WithContext(ctx).Delete(&Product{}, req.GetId())
	if res.Error != nil {
		return nil, grpcx.Internal(ctx, s.log, "delete product", res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, status.Error(codes.NotFound, "product not found")
	}
	s.cache.Delete(ctx, productKey(req.GetId()))
	s.invalidateListCache(ctx)
	return &productv1.DeleteProductResponse{}, nil
}

// HandleReviewEvent keeps the rating aggregates in sync with review-service.
func (s *Service) HandleReviewEvent(ctx context.Context, ev events.Event) error {
	var sign int64
	switch ev.Type {
	case events.ReviewCreated:
		sign = 1
	case events.ReviewDeleted:
		sign = -1
	default:
		return nil
	}

	var data events.ReviewData
	if err := ev.Decode(&data); err != nil {
		return err
	}
	if data.Rating < 1 || data.Rating > 5 {
		return fmt.Errorf("invalid rating %d", data.Rating)
	}

	err := events.ProcessOnce(ctx, s.db, "product-service.ratings", ev, func(tx *gorm.DB) error {
		return tx.Model(&Product{}).Unscoped().
			Where("id = ? AND rating_count + ? >= 0", data.ProductID, sign).
			Updates(map[string]any{
				"rating_count": gorm.Expr("rating_count + ?", sign),
				"rating_sum":   gorm.Expr("rating_sum + ?", sign*int64(data.Rating)),
			}).Error
	})
	if err != nil {
		return err
	}
	s.cache.Delete(ctx, productKey(data.ProductID))
	s.invalidateListCache(ctx)
	return nil
}

func validateProduct(name string, priceCents int64) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 200 {
		return status.Error(codes.InvalidArgument, "name must be 1-200 characters")
	}
	if priceCents <= 0 {
		return status.Error(codes.InvalidArgument, "price_cents must be positive")
	}
	return nil
}

func uniqueIDs(ids []uint64) []uint64 {
	seen := make(map[uint64]bool, len(ids))
	out := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLike(s string) string { return likeEscaper.Replace(s) }

func categoryToProto(c Category) *productv1.Category {
	return &productv1.Category{Id: c.ID, Name: c.Name}
}

func productToProto(p Product) *productv1.Product {
	return &productv1.Product{
		Id:            p.ID,
		Name:          p.Name,
		Description:   p.Description,
		PriceCents:    p.PriceCents,
		Category:      categoryToProto(p.Category),
		RatingAverage: p.RatingAverage(),
		RatingCount:   p.RatingCount,
	}
}
