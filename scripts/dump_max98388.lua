function main()

	while(1)
	do
    		send("max98388 dump 0\r\n")
    		delay(100)
    		send("max98388 dump 1\r\n")
    		delay(1000)
	end
end
