function main()
	for i = 0, 100 do
		send(string.format("prompt play %d 1 13\r\n", i))

		local res = wait("Failed to start prompt sound | ret=-3", 100)
		if res then
			break
		end

		wait("[prompt] finished", 10000)
	end
end
