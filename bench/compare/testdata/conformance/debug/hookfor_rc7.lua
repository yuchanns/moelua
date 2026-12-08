-- debug/hookfor_rc7.lua: cases that differ from C Lua 5.5.1 for RC7 (count hook instruction accounting).
-- Split from hookfor.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "for.lua_iter.count.0", "for.next.count.0", "for.ipairs.count.0", "for.pairs.count.0",
    "for.close.count.0", "for.lua_iter.count.1", "for.next.count.1", "for.ipairs.count.1",
    "for.pairs.count.1", "for.close.count.1", "for.lua_iter.count.2", "for.next.count.2",
    "for.ipairs.count.2", "for.pairs.count.2", "for.close.count.2", "for.lua_iter.count.3",
    "for.next.count.3", "for.ipairs.count.3", "for.pairs.count.3", "for.close.count.3",
  },
}
-- count/line hook events around generic-for (TFORPREP/TFORCALL/TFORLOOP fused dispatch in C)
local function lines(mask, count, body)
  local o = {}
  debug.sethook(function(e, l) local i = debug.getinfo(2, "Sl"); o[#o + 1] = e:sub(1, 1) .. i.what:sub(1, 1) .. (l or i.currentline) end, mask, count)
  body()
  debug.sethook()
  return table.concat(o, ",")
end
local function it(s, k) if k < s then return k + 1 end end
for n = 0, 3 do
  T("for.lua_iter.count." .. n, function() return lines("", 1, function() for k in it, n, 0 do end end) end)
  T("for.lua_iter.line." .. n, function() return lines("l", nil, function()
    for k in it, n, 0 do
      local x = k
    end
  end) end)
  local t = {}
  for i = 1, n do t[i] = i end
  T("for.next.count." .. n, function() return lines("", 1, function() for k in next, t do end end) end)
  T("for.ipairs.count." .. n, function() return lines("", 1, function() for k in ipairs(t) do end end) end)
  T("for.pairs.count." .. n, function() return lines("", 1, function() for k in pairs(t) do end end) end)
  T("for.ipairs.line." .. n, function() return lines("l", nil, function()
    for k, v in ipairs(t) do
      local x = v
    end
  end) end)
  T("for.ipairs.oneline." .. n, function() return lines("l", nil, function() for k, v in ipairs(t) do local x = v end end) end)
  T("for.num.count." .. n, function() return lines("", 1, function() for i = 1, n do end end) end)
  T("for.num.line." .. n, function() return lines("l", nil, function()
    for i = 1, n do
      local x = i
    end
  end) end)
  T("for.close.count." .. n, function() return lines("", 1, function() for k in it, n, 0, nil do end end) end)
  T("for.lcr." .. n, function() return lines("lcr", nil, function()
    for k in it, n, 0 do
      local x = k
    end
  end) end)
end
