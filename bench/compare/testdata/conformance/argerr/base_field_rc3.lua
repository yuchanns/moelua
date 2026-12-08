-- argerr/base_field_rc3.lua: cases that differ from C Lua 5.5.1 for RC3 (position prefix added to errors raised inside C functions).
-- Split from base_field.lua; sibling cases live in adjacent scripts.
local T, P, S, SL = dofile("prelude.lua"){
  only = {
    "base.next.tbl",
  },
}
-- base library argument errors, called by global name
local fns = {
  "assert","collectgarbage","dofile","error","getmetatable","ipairs","load","loadfile","next","pairs",
  "pcall","print","rawequal","rawget","rawlen","rawset","select","setmetatable","tonumber","tostring","type","xpcall",
}
local bad = { {"none"}, {"nil", nil}, {"tbl", {}}, {"num", 1}, {"str", "x"}, {"bool", true}, {"fn", print}, {"neg", -1}, {"flt", 1.5} }
local skip = { dofile = { none = true, ["nil"] = true }, loadfile = { none = true, ["nil"] = true }, print = true, tostring = { tbl = true, fn = true }, pcall = { fn = true }, xpcall = { fn = true } }
for _, n in ipairs(fns) do
  if skip[n] ~= true then
    for _, b in ipairs(bad) do
      if not (skip[n] and skip[n][b[1]]) then
        local call = load("local v = ...; return " .. n .. (b[1] == "none" and "()" or "(v, v)"), "=base")
        T("base." .. n .. "." .. b[1], call, b[2])
      end
    end
  end
end
