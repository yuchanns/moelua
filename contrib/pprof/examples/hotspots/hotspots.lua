local function compute_hot()
    local sum = 0
    for i = 1, 2500000 do
        sum = sum + (i % 97) * (i % 31)
    end
    return sum
end

local function compute_cold()
    local sum = 0
    for i = 1, 2000 do sum = sum + i end
    return sum
end

local function allocate_hot()
    local values = {}
    for i = 1, 256 do values[i] = string.rep("allocation-hot-", 256) .. i end
    return values
end

local function allocate_cold()
    return { "one small object", 42 }
end

local function request()
    local result = compute_hot() + compute_cold()
    -- Keep the latest batch live, while older batches become collectible.
    retained = allocate_hot()
    cold_result = allocate_cold()
    return result
end

local result = request()
return result
