package gateway

// 在共享状态完成原子更新后记录分钟汇总。统计键出错不应使已生效的选路决定被当作失败重试。
// 只接受网关状态机给出的固定事件，不保存挂牌、用户或请求信息。
const lineOutcomeLua = `
if ARGV[5] and ARGV[5] ~= "" and KEYS[3] then
  redis.pcall("hincrby",KEYS[3],ARGV[5],1)
  redis.pcall("expire",KEYS[3],3900)
end
`
