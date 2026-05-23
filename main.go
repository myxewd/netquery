package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// GraphQL Query Code
const querycode = `
query GetDeviceAndIpByMac($mac: StrFilterLookup!) {
  mac_address_list(filters: { mac_address: $mac }) {
    mac_address
    assigned_object {
      __typename
      ... on InterfaceType {
        id
        name
        device {
          id
          name
          status
        }
        ip_addresses {
          id
          address
          status
        }
        bridge {
          id
          name
          ip_addresses {
            id
            address
            status
          }
        }
        lag {
          id
          name
          ip_addresses {
            id
            address
            status
          }
        }
        parent {
          id
          name
          ip_addresses {
            id
            address
            status
          }
        }
      }
      ... on VMInterfaceType {
        id
        name
        virtual_machine {
          id
          name
          status
        }
        ip_addresses {
          id
          address
          status
        }
      }
    }
  }
}
query GetInterfaceTopology($id: ID!) {
  interface(id: $id) {
    id
    name
    ip_addresses {
      id
      address
      status
    }
    bridge {
      id
    }
    lag {
      id
    }
    parent {
      id
    }
  }
}
query GetVMInterfaceTopology($id: ID!) {
  vm_interface(id: $id) {
    id
    name
    ip_addresses {
      id
      address
      status
    }
    bridge {
      id
    }
    parent {
      id
    }
  }
}
`

type GraphQLRequestBody struct {
	OperationName string                 `json:"operationName"`
	Query         string                 `json:"query"`
	Variables     map[string]interface{} `json:"variables"`
}

type NetBoxClient struct {
	URL        string
	Token      string
	HTTPClient *http.Client
}

type Stack []string

func (s *Stack) Push(v string) {
	*s = append(*s, v)
}

func (s *Stack) Pop() (string, bool) {
	if len(*s) == 0 {
		return "", false
	}
	index := len(*s) - 1
	val := (*s)[index]
	*s = (*s)[:index]
	return val, true
}

func (s *Stack) Peek() (string, bool) {
	if len(*s) == 0 {
		return "", false
	}
	return (*s)[len(*s)-1], true
}

func (s *Stack) IsEmpty() bool {
	return len(*s) == 0
}

func (n *NetBoxClient) doGraphQL(ctx context.Context, queryfunc string, vars map[string]interface{}) ([]byte, error) {
	reqBody := GraphQLRequestBody{
		OperationName: queryfunc,
		Query:         querycode,
		Variables:     vars,
	}
	jsonBytes, _ := json.Marshal(reqBody)

	req, err := http.NewRequestWithContext(ctx, "POST", n.URL+"/graphql/", bytes.NewBuffer(jsonBytes))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+n.Token)

	resp, err := n.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("netbox api returned status %d", resp.StatusCode)
	}

	return io.ReadAll(resp.Body)
}

var endpoint string
var token string
var globalCache *LocalCache

func main() {
	endpoint = strings.TrimSpace(os.Getenv("WS_NETBOX_ENDPOINT"))
	webhookRoute := strings.TrimSpace(os.Getenv("WS_NETBOX_WEBHOOK_ROUTE"))
	token = strings.TrimSpace(os.Getenv("WS_NETBOX_TOKEN"))
	route := strings.TrimSpace(os.Getenv("WS_ROUTE"))
	if endpoint == "" {
		log.Fatal("ERROR: Environment variable 'WS_NETBOX_ENDPOINT' is required but not set.")
	}
	if token == "" {
		log.Fatal("ERROR: Environment variable 'WS_NETBOX_TOKEN' is required but not set.")
	}
	endpoint = strings.TrimSuffix(endpoint, "/")

	globalCache = NewLocalCache()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go startMacSyncWorker(ctx, 5*time.Minute, 10*time.Minute)

	r := gin.Default()

	if route == "" {
		route = "/api/v1/mac2ip"
	} else {
		route = strings.TrimSuffix(route, "/")
	}
	if webhookRoute == "" {
		webhookRoute = "/api/v1/mac2ip/delete"
	} else {
		webhookRoute = strings.TrimSuffix(webhookRoute, "/")
	}
	r.GET(route, handler)
	r.POST(webhookRoute, delCacheHandler)

	r.Run(":8080")
}

func handler(c *gin.Context) {
	mac := strings.ToUpper(strings.TrimSpace(c.Query("mac")))
	if mac == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "parameter 'mac' is required"})
		return
	}

	if val, found := globalCache.Get(mac); found {
		if res, ok := val.(*TopologyResult); ok {
			c.JSON(http.StatusOK, gin.H{
				"error":       nil,
				"mac_address": mac,
				"interface":   res.Interface,
				"machine":     res.Machine,
				"ip_address":  res.IPAddress,
			})
			return
		}
	}

	res, err := findTopology(c.Request.Context(), mac)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	globalCache.Set(mac, res, "topology", 5*time.Minute)

	c.JSON(http.StatusOK, gin.H{
		"error":       nil,
		"mac_address": mac,
		"interface":   res.Interface,
		"machine":     res.Machine,
		"ip_address":  res.IPAddress,
	})
}

type TopologyResult struct {
	Interface string `json:"interface"`
	IPAddress string `json:"ip_address"`
	Machine   string `json:"machine"`
}

func findTopology(ctx context.Context, mac string) (*TopologyResult, error) {
	nb := &NetBoxClient{
		URL:        endpoint,
		Token:      token,
		HTTPClient: &http.Client{Timeout: 5 * time.Second}, // 调低超时，防止拖死
	}

	macQueryRet, err := nb.doGraphQL(ctx, "GetDeviceAndIpByMac", map[string]interface{}{
		"mac": map[string]interface{}{"exact": mac},
	})
	if err != nil {
		return nil, err
	}

	res := gjson.ParseBytes(macQueryRet)
	if res.Get("data.mac_address_list.#").Int() == 0 {
		return nil, fmt.Errorf("mac not found")
	}

	assignedObj := res.Get("data.mac_address_list.0.assigned_object")
	if !assignedObj.Exists() || assignedObj.Type == gjson.Null {
		return nil, fmt.Errorf("mac unassigned")
	}

	interfaceType := assignedObj.Get("__typename").String()
	var ipaddr, machineName, interfaceName, interfaceID, queryFuncName string
	var s Stack
	checked := make(map[string]struct{})
	status := 0
	maxDepth := 20
	nowDepth := 0

MainLoop:
	for ipaddr == "" && nowDepth < maxDepth {
		switch interfaceType {
		case "InterfaceType":
			queryFuncName = "GetInterfaceTopology"
			if status == 0 {
				interfaceID = assignedObj.Get("id").String()
				machineName = assignedObj.Get("device.name").String()
				interfaceName = assignedObj.Get("name").String()
				if ipaddr = assignedObj.Get("ip_addresses.0.address").String(); ipaddr != "" {
					break MainLoop
				}
				status = 1
				s.Push(interfaceID)
			} else {
				currIf := res.Get("data.interface")
				if ipaddr = currIf.Get("ip_addresses.0.address").String(); ipaddr != "" {
					interfaceID = currIf.Get("id").String()
					interfaceName = currIf.Get("name").String()
					break MainLoop
				}
				if id := currIf.Get("bridge.id").String(); id != "" {
					s.Push(id)
				}
				if id := currIf.Get("parent.id").String(); id != "" {
					s.Push(id)
				}
				if id := currIf.Get("lag.id").String(); id != "" {
					s.Push(id)
				}
			}
		case "VMInterfaceType":
			queryFuncName = "GetVMInterfaceTopology"
			if status == 0 {
				machineName = assignedObj.Get("virtual_machine.name").String()
				interfaceID = assignedObj.Get("id").String()
				interfaceName = assignedObj.Get("name").String()
				if ipaddr = assignedObj.Get("ip_addresses.0.address").String(); ipaddr != "" {
					break MainLoop
				}
				status = 1
				s.Push(interfaceID)
			} else {
				currVmIf := res.Get("data.vm_interface")
				if ipaddr = currVmIf.Get("ip_addresses.0.address").String(); ipaddr != "" {
					interfaceID = currVmIf.Get("id").String()
					interfaceName = currVmIf.Get("name").String()
					break MainLoop
				}
				if id := currVmIf.Get("bridge.id").String(); id != "" {
					s.Push(id)
				}
				if id := currVmIf.Get("parent.id").String(); id != "" {
					s.Push(id)
				}
			}
		default:
			return nil, fmt.Errorf("unknown interface type: %s", interfaceType)
		}

		ifchecked := true
		var nextInterfaceID string
		for ifchecked {
			if s.IsEmpty() {
				break MainLoop
			}
			nextInterfaceID, _ = s.Pop()
			if _, exists := checked[nextInterfaceID]; !exists {
				ifchecked = false
			}
			checked[nextInterfaceID] = struct{}{}
		}

		macQueryRet, err = nb.doGraphQL(ctx, queryFuncName, map[string]interface{}{"id": nextInterfaceID})
		if err != nil {
			return nil, err
		}

		res = gjson.ParseBytes(macQueryRet)
		if queryFuncName == "GetInterfaceTopology" {
			interfaceType = "InterfaceType"
		} else {
			interfaceType = "VMInterfaceType"
		}
		nowDepth++
	}

	if ipaddr == "" {
		return nil, fmt.Errorf("ip not found within depth")
	}

	return &TopologyResult{
		Interface: interfaceName,
		IPAddress: ipaddr,
		Machine:   machineName,
	}, nil
}

func delCacheHandler(c *gin.Context) {
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read request body"})
		return
	}

	payload := gjson.ParseBytes(bodyBytes)

	oldIP := payload.Get("snapshots.prechange.address").String()
	newIP := payload.Get("snapshots.postchange.address").String()

	if oldIP == "" || newIP == "" {
		c.JSON(http.StatusOK, gin.H{"status": "ignored", "message": "no valid ip variation"})
		return
	}

	updated := false
	globalCache.mu.Lock()
	for _, item := range globalCache.items {
		if res, ok := item.value.(*TopologyResult); ok {
			if res.IPAddress == oldIP {
				res.IPAddress = newIP
				updated = true
				break
			}
		}
	}
	globalCache.mu.Unlock()
	if updated {
		log.Printf("[Webhook] NetBox IP change detected: successfully migrated cache from %s to %s", oldIP, newIP)
		c.JSON(http.StatusOK, gin.H{"error": nil, "status": "updated", "from": oldIP, "to": newIP})
	} else {
		log.Printf("[Webhook] NetBox IP changed (%s -> %s), but no matching record found in local cache.", oldIP, newIP)
		c.JSON(http.StatusOK, gin.H{"error": nil, "status": "not_found", "message": "ip not in cache"})
	}
}

// 缓存/后台逻辑
type cacheItem struct {
	value      interface{}
	itemType   string
	expiration time.Time
}

type LocalCache struct {
	mu    sync.RWMutex
	items map[string]cacheItem
}

func NewLocalCache() *LocalCache {
	return &LocalCache{
		items: make(map[string]cacheItem),
	}
}

// Set 设置缓存值与 TTL
func (c *LocalCache) Set(key string, val interface{}, itemType string, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items[key] = cacheItem{
		value:      val,
		itemType:   itemType,
		expiration: time.Now().Add(ttl),
	}
}

// Get 获取未过期的缓存
func (c *LocalCache) Get(key string) (interface{}, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	item, exists := c.items[key]
	if !exists {
		return nil, false
	}
	// 检查是否过期
	if time.Now().After(item.expiration) {
		return nil, false
	}
	return item.value, true
}

// Delete 删除缓存项
func (c *LocalCache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, key)
}

func startMacSyncWorker(ctx context.Context, interval time.Duration, ttl time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	// 启动时立即执行一次同步
	syncMacAddresses(ctx, ttl)

	for {
		select {
		case <-ctx.Done():
			log.Println("Background MAC sync worker stopped.")
			return
		case <-ticker.C:
			syncMacAddresses(ctx, ttl)
		}
	}
}

// 具体的拉取与同步逻辑
func syncMacAddresses(ctx context.Context, ttl time.Duration) {
	log.Println("Starting background sync from NetBox MAC list...")
	client := &http.Client{Timeout: 30 * time.Second}

	req, err := http.NewRequestWithContext(ctx, "GET", endpoint+"/api/dcim/mac-addresses/?limit=1000", nil)
	if err != nil {
		log.Printf("Worker error creating request: %v", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := client.Do(req)
	if err != nil {
		log.Printf("Worker error fetching MAC list: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("Worker received non-200 status: %d", resp.StatusCode)
		return
	}

	// 解析 NetBox REST API 返回的列表
	var apiResponse struct {
		Results []struct {
			MacAddress string `json:"mac_address"`
		} `json:"results"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&apiResponse); err != nil {
		log.Printf("Worker error decoding JSON: %v", err)
		return
	}

	log.Printf("Fetched %d MAC addresses from NetBox. Starting individual topology warming...", len(apiResponse.Results))

	successCount := 0
	for _, item := range apiResponse.Results {
		mac := strings.ToUpper(strings.TrimSpace(item.MacAddress))
		if mac == "" {
			continue
		}

		res, err := findTopology(ctx, mac)
		if err != nil {
			continue
		}

		globalCache.Set(mac, res, "topology", ttl)
		successCount++
	}

	log.Printf("Background cache warming finished. Successfully cached %d active topologies.", successCount)
}
