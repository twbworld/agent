package common

// MCP 工具调用的通用字段常量
const (
	MCPArgUserId  = "user_id"
	MCPArgGoodsId = "goods_id"
	MCPArgOrderId = "order_id"
)

// ToolArgsQuery 对应 Dashboard (MCP) 业务的通用查询参数
type ToolArgsQuery struct {
	GoodsID  string `json:"goods_id,omitempty"`
	OrderID  string `json:"order_id,omitempty"`
	UserID   string `json:"user_id,omitempty"`
	PageNo   int    `json:"page_no,omitempty"`
	PageSize int    `json:"page_size,omitempty"`
}

// QueryUserResponse MCP 用户详情响应
type QueryUserResponse struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
	Name   string `json:"name"`
	Phone  string `json:"phone"`
	Email  string `json:"email"`
	Level  string `json:"level"`
}

// QueryGoodsResponse MCP 商品详情响应
type QueryGoodsResponse struct {
	ID         string   `json:"id"`
	GoodsID    string   `json:"goods_id"`
	Title      string   `json:"title"`
	Price      float64  `json:"price"`
	PicUrl     string   `json:"picUrl"`
	Desc       string   `json:"desc"`
	SKUSummary string   `json:"sku_summary"`
	Status     string   `json:"status"`
	Stock      int      `json:"stock"`
	SalesCount int      `json:"sales_count"`
	Tags       []string `json:"tags"`
}

// QueryOrderResponse MCP 订单详情响应
type QueryOrderResponse struct {
	ID          string  `json:"id"`
	OrderID     string  `json:"order_id"`
	CreatedAt   string  `json:"created_at"`
	Status      string  `json:"status"`
	TotalAmount float64 `json:"total_amount"`
	Address     string  `json:"address"`
}

// OrderItem 订单列表项
type OrderItem struct {
	ID          string  `json:"id"`
	CreatedAt   string  `json:"created_at"`
	Status      string  `json:"status"`
	TotalAmount float64 `json:"total_amount"`
	Address     string  `json:"address"`
}

// QueryOrderListResponse MCP 订单列表响应
type QueryOrderListResponse struct {
	UserID string      `json:"user_id"`
	Page   int         `json:"page"`
	Total  int         `json:"total"`
	Items  []OrderItem `json:"items"`
}
