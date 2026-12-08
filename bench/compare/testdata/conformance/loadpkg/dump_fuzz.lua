-- loadpkg/dump_fuzz.lua: cases that match C Lua 5.5.1.
local T, P, S, SL = dofile("prelude.lua"){
  skip = {
    "df.trunc.1", "df.trunc.2", "df.trunc.3", "df.trunc.4", "df.trunc.5", "df.trunc.6",
    "df.trunc.7", "df.trunc.8", "df.trunc.9", "df.trunc.10", "df.trunc.11", "df.trunc.12",
    "df.trunc.13", "df.trunc.14", "df.trunc.15", "df.trunc.16", "df.trunc.17", "df.trunc.18",
    "df.trunc.19", "df.trunc.20", "df.trunc.21", "df.trunc.22", "df.trunc.23", "df.trunc.24",
    "df.trunc.25", "df.trunc.26", "df.trunc.27", "df.trunc.28", "df.trunc.29", "df.trunc.30",
    "df.trunc.31", "df.trunc.32", "df.trunc.33", "df.trunc.34", "df.trunc.35", "df.trunc.36",
    "df.trunc.37", "df.trunc.38", "df.trunc.39", "df.trunc.40", "df.trunc.41", "df.trunc.42",
    "df.trunc.43", "df.trunc.44", "df.trunc.45", "df.trunc.46", "df.trunc.47", "df.trunc.48",
    "df.trunc.49", "df.trunc.50", "df.trunc.51", "df.trunc.52", "df.trunc.53", "df.trunc.54",
    "df.trunc.55", "df.trunc.56", "df.trunc.57", "df.trunc.58", "df.trunc.59", "df.trunc.60",
    "df.trunc.61", "df.trunc.62", "df.trunc.63", "df.trunc.64", "df.trunc.65", "df.trunc.66",
    "df.trunc.67", "df.trunc.68", "df.trunc.69", "df.trunc.70", "df.trunc.71", "df.trunc.72",
    "df.trunc.73", "df.trunc.74", "df.trunc.75", "df.trunc.76", "df.trunc.77", "df.trunc.78",
    "df.trunc.79", "df.trunc.80", "df.trunc.81", "df.trunc.82", "df.trunc.83", "df.trunc.84",
    "df.trunc.85", "df.trunc.86", "df.trunc.87", "df.trunc.88", "df.trunc.89", "df.trunc.90",
    "df.trunc.91", "df.trunc.92", "df.trunc.93", "df.trunc.94", "df.trunc.95", "df.trunc.96",
    "df.trunc.97", "df.trunc.98", "df.trunc.99", "df.trunc.100", "df.trunc.101", "df.trunc.102",
    "df.trunc.103", "df.trunc.104", "df.trunc.105", "df.trunc.106", "df.trunc.107", "df.trunc.108",
    "df.trunc.109", "df.trunc.110", "df.trunc.111", "df.trunc.112", "df.trunc.113", "df.trunc.114",
    "df.trunc.115", "df.trunc.116", "df.trunc.117", "df.trunc.118", "df.trunc.119", "df.trunc.120",
    "df.trunc.121", "df.trunc.122", "df.trunc.123", "df.trunc.124", "df.trunc.125", "df.trunc.126",
    "df.trunc.127", "df.trunc.128", "df.trunc.129", "df.trunc.130", "df.trunc.131", "df.trunc.132",
    "df.trunc.133", "df.trunc.134", "df.trunc.135", "df.trunc.136", "df.trunc.137", "df.trunc.138",
    "df.trunc.139", "df.trunc.140", "df.trunc.141", "df.flip.2.1", "df.flip.2.128",
    "df.flip.2.255", "df.flip.3.1", "df.flip.3.128", "df.flip.3.255", "df.flip.4.1",
    "df.flip.4.128", "df.flip.4.255", "df.flip.5.1", "df.flip.5.128", "df.flip.5.255",
    "df.flip.6.1", "df.flip.6.128", "df.flip.6.255", "df.flip.7.1", "df.flip.7.128",
    "df.flip.7.255", "df.flip.8.1", "df.flip.8.128", "df.flip.8.255", "df.flip.9.1",
    "df.flip.9.128", "df.flip.9.255", "df.flip.10.1", "df.flip.10.128", "df.flip.10.255",
    "df.flip.11.1", "df.flip.11.128", "df.flip.11.255", "df.flip.12.1", "df.flip.12.128",
    "df.flip.12.255", "df.flip.13.1", "df.flip.13.128", "df.flip.13.255", "df.flip.14.1",
    "df.flip.14.128", "df.flip.14.255", "df.flip.15.1", "df.flip.15.128", "df.flip.15.255",
    "df.flip.16.1", "df.flip.16.128", "df.flip.16.255", "df.flip.17.1", "df.flip.17.128",
    "df.flip.17.255", "df.flip.18.1", "df.flip.18.128", "df.flip.18.255", "df.flip.19.1",
    "df.flip.19.128", "df.flip.19.255", "df.flip.20.1", "df.flip.20.128", "df.flip.20.255",
    "df.flip.21.1", "df.flip.21.128", "df.flip.21.255", "df.flip.22.1", "df.flip.22.128",
    "df.flip.22.255", "df.flip.23.1", "df.flip.23.128", "df.flip.23.255", "df.flip.24.1",
    "df.flip.24.128", "df.flip.24.255", "df.flip.25.1", "df.flip.25.128", "df.flip.25.255",
    "df.flip.26.1", "df.flip.26.128", "df.flip.26.255", "df.flip.27.1", "df.flip.27.128",
    "df.flip.27.255", "df.flip.28.1", "df.flip.28.128", "df.flip.28.255", "df.flip.29.1",
    "df.flip.29.128", "df.flip.29.255", "df.flip.30.1", "df.flip.30.128", "df.flip.30.255",
    "df.flip.31.1", "df.flip.31.128", "df.flip.31.255", "df.flip.32.1", "df.flip.32.128",
    "df.flip.32.255", "df.flip.33.1", "df.flip.33.128", "df.flip.33.255", "df.flip.34.1",
    "df.flip.34.128", "df.flip.34.255", "df.flip.35.1", "df.flip.35.128", "df.flip.35.255",
    "df.flip.36.1", "df.flip.36.128", "df.flip.36.255", "df.flip.37.1", "df.flip.37.128",
    "df.flip.37.255", "df.flip.38.1", "df.flip.38.128", "df.flip.38.255", "df.flip.39.1",
    "df.flip.39.128", "df.flip.39.255", "df.flip.40.1", "df.flip.40.128", "df.flip.40.255",
    "df.flip.41.1", "df.flip.41.128", "df.flip.41.255", "df.flip.42.128", "df.flip.43.128",
    "df.flip.44.128", "df.flip.45.1", "df.flip.45.128", "df.flip.45.255", "df.flip.46.255",
    "df.flip.47.1", "df.flip.47.128", "df.flip.47.255", "df.flip.49.1", "df.flip.49.255",
    "df.flip.50.255", "df.flip.51.255", "df.flip.53.1", "df.flip.53.255", "df.flip.57.255",
    "df.flip.59.128", "df.flip.59.255", "df.flip.61.1", "df.flip.62.1", "df.flip.63.1",
    "df.flip.63.128", "df.flip.63.255", "df.flip.64.1", "df.flip.64.128", "df.flip.64.255",
    "df.flip.65.1", "df.flip.65.128", "df.flip.66.1", "df.flip.67.1", "df.flip.67.128",
    "df.flip.67.255", "df.flip.68.1", "df.flip.68.128", "df.flip.68.255", "df.flip.69.1",
    "df.flip.70.1", "df.flip.70.128", "df.flip.70.255", "df.flip.71.1", "df.flip.73.1",
    "df.flip.74.128", "df.flip.75.1", "df.flip.75.128", "df.flip.75.255", "df.flip.76.1",
    "df.flip.76.128", "df.flip.76.255", "df.flip.79.128", "df.flip.83.128", "df.flip.85.1",
    "df.flip.85.128", "df.flip.85.255", "df.flip.86.1", "df.flip.86.128", "df.flip.86.255",
    "df.flip.87.1", "df.flip.87.128", "df.flip.87.255", "df.flip.90.1", "df.flip.90.128",
    "df.flip.90.255", "df.flip.99.1", "df.flip.99.128", "df.flip.99.255", "df.flip.100.1",
    "df.flip.100.128", "df.flip.100.255", "df.flip.101.128", "df.flip.102.128", "df.flip.103.128",
    "df.flip.103.255", "df.flip.104.1", "df.flip.104.128", "df.flip.104.255", "df.flip.106.1",
    "df.flip.106.128", "df.flip.106.255", "df.flip.110.1", "df.flip.110.255", "df.flip.111.1",
    "df.flip.111.128", "df.flip.111.255", "df.flip.113.1", "df.flip.114.1", "df.flip.114.255",
    "df.flip.115.128", "df.flip.115.255", "df.flip.117.1", "df.flip.118.1", "df.flip.118.255",
    "df.flip.125.1", "df.flip.125.128", "df.flip.125.255", "df.flip.126.1", "df.flip.126.128",
    "df.flip.126.255", "df.flip.127.255", "df.flip.128.128", "df.flip.130.1", "df.flip.130.128",
    "df.flip.130.255", "df.flip.131.128", "df.flip.131.255", "df.flip.132.128", "df.flip.132.255",
    "df.flip.133.1", "df.flip.133.128", "df.flip.133.255", "df.flip.134.1", "df.flip.134.128",
    "df.flip.134.255", "df.flip.135.1", "df.flip.135.128", "df.flip.135.255", "df.flip.136.1",
    "df.flip.136.128", "df.flip.136.255", "df.flip.137.128", "df.flip.137.255", "df.flip.138.128",
    "df.flip.138.255", "df.flip.139.1", "df.flip.139.128", "df.flip.139.255", "df.flip.140.1",
    "df.flip.140.128", "df.flip.140.255", "df.flip.141.1", "df.flip.141.128", "df.flip.141.255",
    "df.flip.142.128", "df.flip.142.255", "df.fullflip.4", "df.fullflip.7", "df.fullflip.10",
    "df.fullflip.13", "df.fullflip.16", "df.fullflip.19", "df.fullflip.22", "df.fullflip.25",
    "df.fullflip.28", "df.fullflip.31", "df.fullflip.34", "df.fullflip.37", "df.fullflip.40",
    "df.fullflip.49", "df.fullflip.58", "df.fullflip.61", "df.fullflip.64", "df.fullflip.67",
    "df.fullflip.70", "df.fullflip.73", "df.fullflip.76", "df.fullflip.79", "df.fullflip.82",
    "df.fullflip.85", "df.fullflip.100", "df.fullflip.103", "df.fullflip.106", "df.fullflip.109",
    "df.fullflip.115", "df.fullflip.118", "df.fullflip.121", "df.fullflip.130", "df.fullflip.142",
    "df.fullflip.148", "df.fullflip.154", "df.fullflip.166", "df.fullflip.172",
  },
}
-- load (never call) every truncation and single-byte corruption of a small binary chunk
-- built from a fixed chunk name so the dump does not depend on the script name
local f = load("return function(a) local t = { a, 'k', 2.5 }; return function() return t[1] end end", "@fuzz.lua")()
local d = string.dump(f, true)
local dfull = string.dump(f)
P("df.len.strip.gt0", #d > 0)
for n = 0, #d - 1 do
  T("df.trunc." .. n, function() local r = table.pack(load(d:sub(1, n), "=t", "b")); return type(r[1]), r[2] end)
end
for i = 1, #d do
  for _, delta in ipairs { 1, 128, 255 } do
    T("df.flip." .. i .. "." .. delta, function()
      local c = string.char((d:byte(i) + delta) % 256)
      local r = table.pack(pcall(load, d:sub(1, i - 1) .. c .. d:sub(i + 1), "=f", "b"))
      if not r[1] then return "loaderr", r[2] end
      return type(r[2]), r[3]
    end)
  end
end
for i = 1, #dfull, 3 do
  T("df.fullflip." .. i, function()
    local c = string.char((dfull:byte(i) ~ 0x40))
    local r = table.pack(pcall(load, dfull:sub(1, i - 1) .. c .. dfull:sub(i + 1), "=g", "b"))
    if not r[1] then return "loaderr", r[2] end
    return type(r[2]), r[3]
  end)
end
